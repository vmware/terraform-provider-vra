// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: MPL-2.0

package vra

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httptransport "github.com/go-openapi/runtime/client"
	"github.com/go-openapi/strfmt"
	"github.com/vmware/vra-sdk-go/pkg/client"
	"github.com/vmware/vra-sdk-go/pkg/models"
)

const (
	testItemID    = "ecf81eda-a225-340f-b88b-bc4fa4c435ba"
	testFormID    = "1a8e0876-19b0-4c72-90f3-2c0a1aab65bb"
	testProjectID = "c8c7adc8-4578-4106-a5b5-219dafb46bc1"
)

func testExternalValidations() []*models.ExternalValidationElement {
	return []*models.ExternalValidationElement{{
		Source: &models.ExternalValueSource{
			ID:   "com.vmware.library.snmp/validateMaxGrade",
			Type: models.ExternalValueSourceTypeScriptAction,
			Parameters: []models.ActionParameter{
				map[string]interface{}{
					"$type": map[string]interface{}{"dataType": "decimal", "isMultiple": false},
					"num":   "maxGrade",
				},
			},
		},
		Target: []string{"maxGrade"},
	}}
}

func TestBuildExternalValidationContext(t *testing.T) {
	validations := testExternalValidations()

	t.Run("pairs the parameters with the values of the fields", func(t *testing.T) {
		got := buildExternalValidationContext(validations, map[string]interface{}{"maxGrade": 10})
		if len(got.ExternalValidations) != 1 {
			t.Fatalf("expected 1 validation, got %d", len(got.ExternalValidations))
		}
		c, ok := got.Context["maxGrade"]
		if !ok || c.DataType != "decimal" || c.Value != 10 {
			t.Fatalf("unexpected context: %#v", got.Context)
		}
	})

	t.Run("data type defaults to string", func(t *testing.T) {
		v := []*models.ExternalValidationElement{{
			Source: &models.ExternalValueSource{Parameters: []models.ActionParameter{map[string]interface{}{"name": "vmName"}}},
		}}
		got := buildExternalValidationContext(v, map[string]interface{}{"vmName": "vm1"})
		if got.Context["vmName"].DataType != "string" {
			t.Fatalf("unexpected context: %#v", got.Context)
		}
	})

	t.Run("a validation without the value of a field is still sent", func(t *testing.T) {
		got := buildExternalValidationContext(validations, map[string]interface{}{"other": 1})
		if len(got.ExternalValidations) != 1 || len(got.Context) != 0 {
			t.Fatalf("expected the validation without context, got %#v", got)
		}
	})

	t.Run("constants are not bound to fields", func(t *testing.T) {
		v := []*models.ExternalValidationElement{{
			Source: &models.ExternalValueSource{Parameters: []models.ActionParameter{
				map[string]interface{}{"mode": "`strict`"},
				map[string]interface{}{"num": "maxGrade"},
			}},
		}}
		got := buildExternalValidationContext(v, map[string]interface{}{"maxGrade": 3})
		if len(got.ExternalValidations) != 1 || len(got.Context) != 1 {
			t.Fatalf("unexpected context: %#v", got)
		}
	})
}

func TestBuildExternalValidationValues(t *testing.T) {
	form := &externalValidationForm{Schema: map[string]externalValidationField{
		"maxGrade": {Default: float64(7)},
		"region":   {Default: "eu"},
		"owner":    {},
	}}
	name := "testCR"
	item := &models.CatalogItem{Name: &name, Type: &models.ResourceReference{ID: "com.vmw.blueprint"}}

	t.Run("default is used when the input is omitted", func(t *testing.T) {
		got := buildExternalValidationValues(form, externalFormValidationRequest{ProjectID: testProjectID}, item)
		if got["maxGrade"] != float64(7) || got["region"] != "eu" {
			t.Fatalf("unexpected values: %#v", got)
		}
		if _, ok := got["owner"]; ok {
			t.Fatalf("field without default must not have a value: %#v", got)
		}
	})

	t.Run("precedence is input, current input, default", func(t *testing.T) {
		got := buildExternalValidationValues(form, externalFormValidationRequest{
			Inputs:        map[string]interface{}{"maxGrade": 10},
			CurrentInputs: map[string]interface{}{"maxGrade": 5, "region": "us"},
		}, item)
		if got["maxGrade"] != 10 || got["region"] != "us" {
			t.Fatalf("unexpected values: %#v", got)
		}
	})

	t.Run("project name is not added when unknown, update flag is false on create", func(t *testing.T) {
		got := buildExternalValidationValues(form, externalFormValidationRequest{ProjectID: testProjectID}, item)
		if _, ok := got["_projectName"]; ok {
			t.Fatalf("unexpected project name: %#v", got)
		}
		if got["_isUpdateAction"] != false {
			t.Fatalf("expected _isUpdateAction=false: %#v", got)
		}
	})

	t.Run("extra fields are added", func(t *testing.T) {
		got := buildExternalValidationValues(form, externalFormValidationRequest{
			ProjectID: testProjectID, ProjectName: "proj", DeploymentName: "dep", Reason: "why", IsUpdate: true,
		}, item)
		want := map[string]interface{}{
			"project": testProjectID, "_projectId": testProjectID, "projectId": testProjectID,
			"_projectName": "proj", "projectName": "proj", "_isUpdateAction": true,
			"deploymentName": "dep", "description": "why",
			"bulkRequestCount": 1, "_catalogItemName": "testCR", "_contentSourceType": "com.vmw.blueprint",
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: expected %v, got %v", k, v, got[k])
			}
		}
	})
}

func TestExternalValidationError(t *testing.T) {
	if err := externalValidationError(nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := externalValidationError([]*models.FormValidationMessage{{Message: ""}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	err := externalValidationError([]*models.FormValidationMessage{
		{FieldID: "maxGrade", Message: "Max value is not valid"}, {Message: "other"},
	})
	if err == nil || !strings.Contains(err.Error(), "maxGrade: Max value is not valid; other") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// formServiceFake serves the catalog and form-service endpoints used by validateExternalForm.
type formServiceFake struct {
	itemFormID     string
	versionFormID  string
	form           string
	formStatus     int
	validateStatus int
	messages       []*models.FormValidationMessage

	validateCalls int
	lastContext   models.ExternalValidationContext
	lastProjectID string
	lastSourceID  string
}

func (f *formServiceFake) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/versions/2"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": "2", "formId": f.versionFormID})
		case r.Method == http.MethodGet && r.URL.Path == "/catalog/api/items/"+testItemID:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": testItemID, "name": "testCR", "type": map[string]interface{}{"id": "com.vmw.blueprint"}, "formId": f.itemFormID,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/iaas/api/projects/"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": testProjectID, "name": "proj"})
		case r.Method == http.MethodGet && r.URL.Path == "/form-service/api/forms/"+testFormID:
			if f.formStatus != 0 {
				w.WriteHeader(f.formStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": testFormID, "name": "testCR", "status": "on", "form": f.form})
		case r.Method == http.MethodPost && r.URL.Path == "/form-service/api/forms/renderer/external-validation":
			f.validateCalls++
			f.lastProjectID = r.URL.Query().Get("projectId")
			f.lastSourceID = r.URL.Query().Get("sourceId")
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &f.lastContext); err != nil {
				t.Errorf("invalid validation request body: %v", err)
			}
			if f.validateStatus != 0 {
				w.WriteHeader(f.validateStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(f.messages)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

const testForm = `{"schema":{"maxGrade":{"type":{"dataType":"decimal"}}},"options":{"externalValidations":[
{"source":{"id":"com.vmware.library.snmp/validateMaxGrade","type":"scriptAction","parameters":[
{"$type":{"dataType":"decimal","isMultiple":false},"num":"maxGrade"}]},"target":["maxGrade"]}]}}`

func TestValidateExternalForm(t *testing.T) {
	req := externalFormValidationRequest{
		CatalogItemID:  testItemID,
		ProjectID:      testProjectID,
		DeploymentName: "dep",
		Inputs:         map[string]interface{}{"maxGrade": 10},
	}

	tests := []struct {
		name         string
		fake         formServiceFake
		req          func(externalFormValidationRequest) externalFormValidationRequest
		wantErr      string
		wantValidate int
		noContext    bool
	}{
		{
			name:         "invalid value fails",
			fake:         formServiceFake{itemFormID: testFormID, form: testForm, messages: []*models.FormValidationMessage{{FieldID: "maxGrade", Severity: "error", Message: "Max value is not valid"}}},
			wantErr:      "maxGrade: Max value is not valid",
			wantValidate: 1,
		},
		{
			name:         "valid value passes",
			fake:         formServiceFake{itemFormID: testFormID, form: testForm, messages: []*models.FormValidationMessage{}},
			wantValidate: 1,
		},
		{
			name: "form of the requested version is used",
			fake: formServiceFake{versionFormID: testFormID, form: testForm, messages: []*models.FormValidationMessage{}},
			req: func(r externalFormValidationRequest) externalFormValidationRequest {
				r.CatalogItemVersion = "2"
				return r
			},
			wantValidate: 1,
		},
		{
			name: "item without custom form is not validated",
			fake: formServiceFake{},
		},
		{
			name: "form without external validations is not validated",
			fake: formServiceFake{itemFormID: testFormID, form: `{"schema":{}}`},
		},
		{
			name: "form service error on get form fails open",
			fake: formServiceFake{itemFormID: testFormID, formStatus: http.StatusForbidden},
		},
		{
			name:         "form service error on validation fails open",
			fake:         formServiceFake{itemFormID: testFormID, form: testForm, validateStatus: http.StatusInternalServerError},
			wantValidate: 1,
		},
		{
			name:         "forbidden on validation fails open",
			fake:         formServiceFake{itemFormID: testFormID, form: testForm, validateStatus: http.StatusForbidden},
			wantValidate: 1,
		},
		{
			name: "unparseable form fails open",
			fake: formServiceFake{itemFormID: testFormID, form: `{not json`},
		},
		{
			name: "validation with a missing field is sent without it",
			fake: formServiceFake{itemFormID: testFormID, form: testForm, messages: []*models.FormValidationMessage{}},
			req: func(r externalFormValidationRequest) externalFormValidationRequest {
				r.Inputs = map[string]interface{}{"other": 1}
				return r
			},
			wantValidate: 1,
			noContext:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := tt.fake
			server := httptest.NewServer(fake.handler(t))
			defer server.Close()

			apiClient := client.New(httptransport.New(strings.TrimPrefix(server.URL, "http://"), "/", []string{"http"}), strfmt.Default)
			r := req
			if tt.req != nil {
				r = tt.req(r)
			}

			err := validateExternalForm(context.Background(), apiClient, r)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
			if fake.validateCalls != tt.wantValidate {
				t.Fatalf("expected %d validation calls, got %d", tt.wantValidate, fake.validateCalls)
			}
			if tt.wantValidate > 0 {
				if fake.lastProjectID != testProjectID || fake.lastSourceID != testItemID {
					t.Errorf("unexpected query: projectId=%s sourceId=%s", fake.lastProjectID, fake.lastSourceID)
				}
				if tt.noContext {
					if len(fake.lastContext.Context) != 0 {
						t.Errorf("expected an empty context: %#v", fake.lastContext.Context)
					}
				} else if c := fake.lastContext.Context["maxGrade"]; c.DataType != "decimal" || c.Value != float64(10) {
					t.Errorf("unexpected context: %#v", fake.lastContext.Context)
				}
			}
		})
	}
}

func TestValidateExternalFormWithoutCatalogItem(t *testing.T) {
	if err := validateExternalForm(context.Background(), nil, externalFormValidationRequest{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
