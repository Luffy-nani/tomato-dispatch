package platform

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
)

type APIError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *APIError) Error() string { return e.Message }

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func NotFound(message ...string) *APIError {
	return newAPIError(http.StatusNotFound, "NOT_FOUND", "resource not found", message)
}

func MethodNotAllowed(message ...string) *APIError {
	return newAPIError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed", message)
}

func BadRequest(message ...string) *APIError {
	return newAPIError(http.StatusBadRequest, "BAD_REQUEST", "bad request", message)
}

func PayloadTooLarge(message ...string) *APIError {
	return newAPIError(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body too large", message)
}

func UnsupportedMediaType(message ...string) *APIError {
	return newAPIError(http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "content type must be application/json", message)
}

func Unauthenticated(message ...string) *APIError {
	return newAPIError(http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", message)
}

func Forbidden(message ...string) *APIError {
	return newAPIError(http.StatusForbidden, "FORBIDDEN", "forbidden", message)
}

func Conflict(message ...string) *APIError {
	return newAPIError(http.StatusConflict, "CONFLICT", "conflict", message)
}

func Validation(details map[string]any) *APIError {
	return &APIError{Status: http.StatusUnprocessableEntity, Code: "VALIDATION_ERROR", Message: "validation failed", Details: nonNilDetails(details)}
}

func TooManyRequests(message ...string) *APIError {
	return newAPIError(http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "too many requests", message)
}

func ServiceUnavailable(message ...string) *APIError {
	return newAPIError(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "service unavailable", message)
}

func Internal(cause ...error) *APIError {
	if len(cause) > 0 && cause[0] != nil {
		slog.Error("internal server error", "error", cause[0])
	}
	return &APIError{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "internal server error", Details: map[string]any{}}
}

func WriteError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		apiErr = Internal(err)
	}
	if apiErr.Status == http.StatusInternalServerError {
		if apiErr.Code != "INTERNAL_ERROR" || apiErr.Message != "internal server error" {
			slog.Error("internal server error", "error", apiErr.Message)
		}
		apiErr = Internal()
	}
	if apiErr.Status < 400 || apiErr.Status > 599 {
		apiErr = Internal()
	}
	writeJSON(w, apiErr.Status, errorEnvelope{
		Error: errorBody{Code: apiErr.Code, Message: apiErr.Message, Details: nonNilDetails(apiErr.Details)},
	})
}

func WriteJSON(w http.ResponseWriter, status int, value any) {
	writeJSON(w, status, value)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		apiErr := Internal(err)
		body, _ = json.Marshal(errorEnvelope{Error: errorBody{
			Code: apiErr.Code, Message: apiErr.Message, Details: apiErr.Details,
		}})
		status = apiErr.Status
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func newAPIError(status int, code, defaultMessage string, message []string) *APIError {
	if len(message) > 0 && message[0] != "" {
		defaultMessage = message[0]
	}
	return &APIError{Status: status, Code: code, Message: defaultMessage, Details: map[string]any{}}
}

func nonNilDetails(details map[string]any) map[string]any {
	if details == nil {
		return map[string]any{}
	}
	return details
}
