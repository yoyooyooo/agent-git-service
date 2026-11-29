package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/ngaut/agent-git-service/internal/integrations"
	"github.com/ngaut/agent-git-service/internal/rest/respond"
	"github.com/ngaut/agent-git-service/internal/service"
)

func (d *Deps) GetRepositoryOnboarding(w http.ResponseWriter, r *http.Request) {
	d.repositoryOnboarding(w, r, "status")
}
func (d *Deps) PlanRepositoryOnboarding(w http.ResponseWriter, r *http.Request) {
	d.repositoryOnboarding(w, r, "plan")
}
func (d *Deps) ApplyRepositoryOnboarding(w http.ResponseWriter, r *http.Request) {
	d.repositoryOnboarding(w, r, "apply")
}

func (d *Deps) repositoryOnboarding(w http.ResponseWriter, r *http.Request, mode string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery != "" || r.Header.Get("Content-Encoding") != "" || len(r.Header.Values("Authorization")) > 1 {
		respond.Error(w, http.StatusBadRequest, "Invalid onboarding envelope")
		return
	}
	var request service.RepositoryOnboardingRequest
	if mode != "status" {
		if r.Header.Get("Content-Type") != "application/json" {
			respond.Error(w, http.StatusUnsupportedMediaType, "Requires application/json")
			return
		}
		var err error
		request, err = decodeRepositoryOnboardingRequest(http.MaxBytesReader(w, r.Body, 16384), mode == "plan")
		if err != nil {
			respond.Error(w, http.StatusBadRequest, "Invalid onboarding request")
			return
		}
	}
	var result service.RepositoryOnboarding
	var err error
	switch mode {
	case "status":
		result, err = d.Svc.RepositoryOnboardingStatus(r.Context(), repoFullName(r))
	case "plan":
		result, err = d.Svc.PlanRepositoryOnboarding(r.Context(), repoFullName(r), request)
	case "apply":
		result, err = d.Svc.ApplyRepositoryOnboarding(r.Context(), repoFullName(r), request)
	}
	if err == nil {
		respond.JSON(w, http.StatusOK, result)
		return
	}
	status, message, code := http.StatusInternalServerError, "Repository onboarding failed", "onboarding_failed"
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		status, message, code = http.StatusUnauthorized, "Requires authentication", "unauthorized"
	case errors.Is(err, service.ErrForbidden):
		status, message, code = http.StatusForbidden, "Native human site administrator required", "forbidden"
	case errors.Is(err, service.ErrNotFound):
		status, message, code = http.StatusNotFound, "Repository not found", "not_found"
	case errors.Is(err, service.ErrValidation):
		status, message, code = http.StatusUnprocessableEntity, "Invalid repository onboarding policy", "validation_failed"
	case errors.Is(err, service.ErrConflict), errors.Is(err, integrations.ErrRepositoryConfigurationChanged):
		status, message, code = http.StatusConflict, "Onboarding plan or configuration changed; inspect again", "onboarding_conflict"
	case errors.Is(err, service.ErrRepositoryOnboardingUnavailable):
		status, message, code = http.StatusServiceUnavailable, "Onboarding incomplete or unavailable; inspect status and a fresh plan", "onboarding_unavailable"
	}
	body := map[string]any{"message": message, "code": code}
	if result.Repository != "" {
		body["onboarding"] = result
	}
	respond.JSON(w, status, body)
}

// Keep the wire boundary unambiguous before policy evaluation: JSON null is not
// an object, and duplicate fields must not select a policy by decoder order.
func decodeRepositoryOnboardingRequest(body io.Reader, plan bool) (service.RepositoryOnboardingRequest, error) {
	var request service.RepositoryOnboardingRequest
	data, err := io.ReadAll(body)
	if err != nil {
		return request, err
	}
	keys := json.NewDecoder(bytes.NewReader(data))
	start, err := keys.Token()
	if err != nil || start != json.Delim('{') {
		return request, errors.New("requires one JSON object")
	}
	seen := make(map[string]bool)
	for keys.More() {
		token, err := keys.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] || (plan && key == "expected_plan") {
			return request, errors.New("unexpected or duplicate field")
		}
		// encoding/json accepts case-insensitive struct-field aliases. The
		// published wire schema accepts only these exact lowercase names.
		switch key {
		case "forgejo_repository", "merge_method", "fast_forward_ack", "ci_backend", "required_checks", "expected_plan":
		default:
			return request, errors.New("unknown field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := keys.Decode(&value); err != nil {
			return request, err
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return request, errors.New("requires one JSON object")
	}
	return request, nil
}
