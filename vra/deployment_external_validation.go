// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: MPL-2.0

package vra

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/go-openapi/strfmt"
	"github.com/vmware/vra-sdk-go/pkg/client"
	"github.com/vmware/vra-sdk-go/pkg/client/catalog_items"
	"github.com/vmware/vra-sdk-go/pkg/client/deployments"
	"github.com/vmware/vra-sdk-go/pkg/client/form_service"
	"github.com/vmware/vra-sdk-go/pkg/client/project"
	"github.com/vmware/vra-sdk-go/pkg/models"
)

// Names of the extra inputs that the UI and the backend add when they run the external validations of a catalog item
// form. _requestedBy, _currentOrgId and _currentOrgName are not available to the provider and are not supported.
const (
	formFieldProject          = "project"
	formFieldBulkRequestCount = "bulkRequestCount"
	formFieldDeploymentName   = "deploymentName"
	formFieldDescription      = "description"
	formFieldCatalogItemName  = "_catalogItemName"
	formFieldProjectID        = "_projectId"
	formFieldProjectIDPlain   = "projectId"
	formFieldProjectName      = "_projectName"
	formFieldProjectNamePlain = "projectName"
	formFieldContentSource    = "_contentSourceType"
	formFieldIsUpdateAction   = "_isUpdateAction"

	formParameterTypeKey = "$type"
)

// externalFormValidationRequest holds everything that is needed to validate the inputs of a catalog item request
// against the external validations of its custom form.
type externalFormValidationRequest struct {
	CatalogItemID      string
	CatalogItemVersion string
	ProjectID          string
	DeploymentName     string
	Reason             string
	// Inputs are the inputs to be sent in the request, already converted to the types of the catalog item schema.
	Inputs map[string]interface{}
	// CurrentInputs are the inputs of the existing deployment (update only).
	CurrentInputs map[string]interface{}
	// IsUpdate is true when the request updates an existing deployment.
	IsUpdate bool
	// ProjectName is the name of the project, if it is known.
	ProjectName string
}

// externalValidationForm is the subset of the custom form definition that is needed to run external validations.
type externalValidationForm struct {
	Schema  map[string]externalValidationField `json:"schema"`
	Options struct {
		ExternalValidations []*models.ExternalValidationElement `json:"externalValidations"`
	} `json:"options"`
}

type externalValidationField struct {
	Default interface{} `json:"default"`
}

// validateExternalForm runs the external validations (vRO actions) of the custom form of a catalog item against the
// inputs of a request, the same way the UI does before it submits a request. The API of the deployment service does
// not run them, so a request made through the API or Terraform would skip the validation rules of the form.
//
// It fails open, like the backend does: only a validation message returned by the form service is returned as an
// error. Everything else (no form, no external validations, missing permissions, form service errors) is logged and
// the request proceeds.
func validateExternalForm(ctx context.Context, apiClient *client.API, req externalFormValidationRequest) error {
	if req.CatalogItemID == "" {
		return nil
	}

	item, formID, err := getCatalogItemForm(apiClient, req.CatalogItemID, req.CatalogItemVersion)
	if err != nil {
		log.Printf("[WARN] Could not get the form of catalog item %s, skipping external form validation: %v", req.CatalogItemID, err)
		return nil
	}
	if formID == "" {
		log.Printf("[DEBUG] Catalog item %s has no custom form, skipping external form validation", req.CatalogItemID)
		return nil
	}

	formResp, err := apiClient.FormService.GetForm(form_service.NewGetFormParams().
		WithContext(ctx).
		WithID(strfmt.UUID(formID)))
	if err != nil {
		log.Printf("[WARN] Could not get form %s, skipping external form validation: %v", formID, err)
		return nil
	}

	form, err := parseExternalValidationForm(formResp.GetPayload().Form)
	if err != nil {
		log.Printf("[WARN] Could not parse form %s, skipping external form validation: %v", formID, err)
		return nil
	}
	if len(form.Options.ExternalValidations) == 0 {
		log.Printf("[DEBUG] Form %s has no external validations", formID)
		return nil
	}

	if req.ProjectName == "" {
		req.ProjectName = getProjectName(apiClient, req.ProjectID)
	}

	values := buildExternalValidationValues(form, req, item)
	validationContext := buildExternalValidationContext(form.Options.ExternalValidations, values)
	if len(validationContext.ExternalValidations) == 0 {
		return nil
	}

	log.Printf("[DEBUG] Running the external validations of form %s for catalog item %s", formID, req.CatalogItemID)
	resp, err := apiClient.FormService.PerformExternalValidation(form_service.NewPerformExternalValidationParams().
		WithContext(ctx).
		WithProjectID(withString(req.ProjectID)).
		WithSourceID(withString(req.CatalogItemID)).
		WithRequest(validationContext))
	if err != nil {
		log.Printf("[WARN] Could not run the external validations of form %s, skipping them: %v", formID, err)
		return nil
	}

	return externalValidationError(resp.GetPayload())
}

// getCatalogItemForm returns the catalog item and the id of the form of the requested version of the item. If no
// version is given, the form of the latest version is returned.
func getCatalogItemForm(apiClient *client.API, catalogItemID, catalogItemVersion string) (*models.CatalogItem, string, error) {
	itemResp, err := apiClient.CatalogItems.GetCatalogItemUsingGET5(catalog_items.NewGetCatalogItemUsingGET5Params().
		WithID(strfmt.UUID(catalogItemID)))
	if err != nil {
		return nil, "", err
	}
	item := itemResp.GetPayload()
	if catalogItemVersion == "" {
		return item, item.FormID, nil
	}

	versionResp, err := apiClient.CatalogItems.GetVersionByIDUsingGET2(catalog_items.NewGetVersionByIDUsingGET2Params().
		WithID(strfmt.UUID(catalogItemID)).
		WithVersionID(catalogItemVersion))
	if err != nil {
		return nil, "", err
	}
	return item, versionResp.GetPayload().FormID, nil
}

func parseExternalValidationForm(formJSON string) (*externalValidationForm, error) {
	form := &externalValidationForm{}
	if strings.TrimSpace(formJSON) == "" {
		return form, nil
	}
	if err := json.Unmarshal([]byte(formJSON), form); err != nil {
		return nil, err
	}
	return form, nil
}

// buildExternalValidationValues returns the values of the form fields the way the form would have them when the
// request is submitted. A value comes from the first of these that has it: the extra fields that the backend adds,
// the inputs of the request, the current inputs of the deployment (update only) and the default value of the field
// in the form. Defaults that are computed by the UI at render time (external values, expressions) are not supported.
func buildExternalValidationValues(form *externalValidationForm, req externalFormValidationRequest, item *models.CatalogItem) map[string]interface{} {
	values := make(map[string]interface{})

	for name, field := range form.Schema {
		if field.Default != nil {
			values[name] = field.Default
		}
	}
	for name, value := range req.CurrentInputs {
		if value != nil {
			values[name] = value
		}
	}
	for name, value := range req.Inputs {
		if value != nil {
			values[name] = value
		}
	}

	values[formFieldProject] = req.ProjectID
	values[formFieldProjectID] = req.ProjectID
	values[formFieldProjectIDPlain] = req.ProjectID
	values[formFieldIsUpdateAction] = req.IsUpdate
	if req.ProjectName != "" {
		values[formFieldProjectName] = req.ProjectName
		values[formFieldProjectNamePlain] = req.ProjectName
	}
	values[formFieldBulkRequestCount] = 1
	values[formFieldDeploymentName] = req.DeploymentName
	values[formFieldDescription] = req.Reason
	if item != nil {
		if item.Name != nil {
			values[formFieldCatalogItemName] = *item.Name
		}
		if item.Type != nil {
			values[formFieldContentSource] = item.Type.ID
		}
	}
	return values
}

// buildExternalValidationContext pairs the form fields that are the parameters of an external validation with their
// values, like the UI does. A parameter whose field has no value is left out of the context and the validation is
// still sent, as the UI does: the form service calls the action without that parameter.
func buildExternalValidationContext(validations []*models.ExternalValidationElement, values map[string]interface{}) *models.ExternalValidationContext {
	validationContext := &models.ExternalValidationContext{
		Context:             make(map[string]models.FormElementContext),
		ExternalValidations: make([]*models.ExternalValidationElement, 0, len(validations)),
	}

	for _, validation := range validations {
		if validation == nil || validation.Source == nil {
			continue
		}

		validationContext.ExternalValidations = append(validationContext.ExternalValidations, validation)
		for _, parameter := range validation.Source.Parameters {
			fieldName, dataType, ok := externalValidationParameterField(parameter)
			if !ok {
				continue
			}
			value, found := values[fieldName]
			if !found {
				log.Printf("[WARN] External validation %q needs the value of field %q, which is not available. It is not sent", validation.Source.ID, fieldName)
				continue
			}
			validationContext.Context[fieldName] = models.FormElementContext{DataType: dataType, Value: value}
		}
	}
	return validationContext
}

// externalValidationParameterField returns the name of the form field that is bound to an action parameter, and
// its data type. An action parameter looks like {"$type": {"dataType": "decimal"}, "<action parameter>": "<field>"}.
// Constants (wrapped in backticks) are resolved by the form service, so they are not bound to any field.
func externalValidationParameterField(parameter models.ActionParameter) (field, dataType string, ok bool) {
	entries, isMap := parameter.(map[string]interface{})
	if !isMap {
		return "", "", false
	}

	dataType = models.FormElementContextDataTypeString
	if t, isTypeMap := entries[formParameterTypeKey].(map[string]interface{}); isTypeMap {
		if dt, isString := t["dataType"].(string); isString && dt != "" {
			dataType = dt
		}
	}

	for key, value := range entries {
		if key == formParameterTypeKey {
			continue
		}
		name, isString := value.(string)
		if !isString || name == "" {
			continue
		}
		if len(name) >= 2 && strings.HasPrefix(name, "`") && strings.HasSuffix(name, "`") {
			continue
		}
		return name, dataType, true
	}
	return "", "", false
}

// externalValidationError returns an error with all the messages of a failed validation, or nil if it passed.
func externalValidationError(messages []*models.FormValidationMessage) error {
	failures := make([]string, 0, len(messages))
	for _, message := range messages {
		if message == nil || message.Message == "" {
			continue
		}
		if message.FieldID != "" {
			failures = append(failures, fmt.Sprintf("%s: %s", message.FieldID, message.Message))
		} else {
			failures = append(failures, message.Message)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("the external validation of the catalog item form failed: %s", strings.Join(failures, "; "))
}

// getDeploymentInputs returns the inputs of a deployment, or nil if they cannot be read.
func getDeploymentInputs(apiClient *client.API, deploymentID strfmt.UUID) map[string]interface{} {
	resp, err := apiClient.Deployments.GetDeploymentByIDV3UsingGET(
		deployments.NewGetDeploymentByIDV3UsingGETParams().
			WithDeploymentID(deploymentID).
			WithAPIVersion(withString(DeploymentsAPIVersion)))
	if err != nil {
		log.Printf("[WARN] Could not get the current inputs of deployment %s: %v", deploymentID, err)
		return nil
	}
	inputs, _ := resp.GetPayload().Inputs.(map[string]interface{})
	return inputs
}

// getProjectName returns the name of a project, or an empty string if it cannot be read.
func getProjectName(apiClient *client.API, projectID string) string {
	if projectID == "" {
		return ""
	}
	resp, err := apiClient.Project.GetProject(project.NewGetProjectParams().WithID(projectID))
	if err != nil {
		log.Printf("[WARN] Could not get the name of project %s: %v", projectID, err)
		return ""
	}
	return resp.GetPayload().Name
}
