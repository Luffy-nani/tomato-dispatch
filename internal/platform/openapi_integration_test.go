package platform_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/orders"
	"github.com/Luffy-nani/tomato-dispatch/internal/payments"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/Luffy-nani/tomato-dispatch/internal/support"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

type openAPIDocument struct {
	OpenAPI    string                               `yaml:"openapi"`
	Paths      map[string]map[string]map[string]any `yaml:"paths"`
	Components map[string]map[string]any            `yaml:"components"`
}

func TestFeatureRoutesAreDocumented(t *testing.T) {
	spec := loadOpenAPIDocument(t)
	issuer := auth.NewTokenIssuer("openapi-test-secret-long-enough")
	features := []struct {
		prefix  string
		handler http.Handler
	}{
		{"/api", auth.NewHandler(nil, issuer)},
		{"/api", orders.NewHandler(nil, issuer, nil)},
		{"/api", tracking.NewHandler(nil, nil, issuer, nil, 20)},
		{"/api", riders.NewHandler(nil, issuer, nil, nil)},
		{"/api", support.NewHandler(nil, issuer, nil, support.Settings{})},
		{"/api/payments", payments.NewHandler(nil, "test-secret", nil)},
	}
	for _, feature := range features {
		routes, ok := feature.handler.(chi.Routes)
		if !ok {
			t.Fatalf("feature handler %T is not walkable", feature.handler)
		}
		if err := chi.Walk(routes, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			path = feature.prefix + path
			operations, ok := spec.Paths[path]
			if !ok {
				t.Errorf("feature route %s %s is missing from OpenAPI", method, path)
				return nil
			}
			if _, ok := operations[strings.ToLower(method)]; !ok {
				t.Errorf("feature method %s %s is missing from OpenAPI", method, path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenAPISchemasAndRateLimitContracts(t *testing.T) {
	document := loadOpenAPIDocument(t)
	if document.OpenAPI != "3.0.3" {
		t.Fatalf("OpenAPI version = %q, want 3.0.3", document.OpenAPI)
	}
	validateOpenAPIReferences(t, document.Components, document.Paths)

	paymentBody := openAPIMap(t, document.Paths["/api/payments/webhook"]["post"]["requestBody"])
	paymentContent := openAPIMap(t, paymentBody["content"])
	paymentJSON := openAPIMap(t, paymentContent["application/json"])
	paymentSchema := openAPIMap(t, paymentJSON["schema"])
	if paymentSchema["$ref"] != "#/components/schemas/PaymentWebhook" {
		t.Fatalf("payment request schema = %v", paymentJSON["schema"])
	}

	registerSchema := openAPIMap(t, document.Components["schemas"]["RegisterRequest"])
	registerProperties := openAPIMap(t, registerSchema["properties"])
	roleSchema := openAPIMap(t, registerProperties["role"])
	if !containsOpenAPIValue(roleSchema["enum"], "rider") {
		t.Fatal("registration role enum does not include rider")
	}

	tracking := document.Paths["/api/orders/{id}/track"]["get"]
	if !containsSecurityRequirement(tracking["security"], "bearerAuth") ||
		!containsSecurityRequirement(tracking["security"], "trackingToken") {
		t.Fatalf("tracking security does not allow either authentication method: %v", tracking["security"])
	}

	rateLimited := openAPIMap(t, document.Components["responses"]["RateLimited"])
	rateHeaders := openAPIMap(t, rateLimited["headers"])
	for _, name := range []string{"Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining"} {
		if _, ok := rateHeaders[name]; !ok {
			t.Errorf("rate-limit response omits %s header", name)
		}
	}
	for _, route := range []struct{ path, method string }{
		{"/api/auth/register", "post"}, {"/api/auth/login", "post"}, {"/api/auth/me", "get"},
		{"/api/orders", "post"}, {"/api/riders/{id}/location", "post"}, {"/api/support/ask", "post"},
	} {
		responses := openAPIMap(t, document.Paths[route.path][route.method]["responses"])
		if _, ok := responses["429"]; !ok {
			t.Errorf("%s %s omits its 429 response", route.method, route.path)
		}
	}
}

func loadOpenAPIDocument(t *testing.T) openAPIDocument {
	t.Helper()
	response := httptest.NewRecorder()
	platform.NewRouter(platform.Dependencies{}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))
	var document openAPIDocument
	if err := yaml.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatalf("parse OpenAPI YAML: %v", err)
	}
	return document
}

func validateOpenAPIReferences(t *testing.T, components map[string]map[string]any, paths map[string]map[string]map[string]any) {
	t.Helper()
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if reference, ok := value["$ref"].(string); ok {
				parts := strings.Split(reference, "/")
				if len(parts) != 4 || parts[0] != "#" || parts[1] != "components" {
					t.Errorf("unsupported or malformed OpenAPI reference %q", reference)
				} else if _, ok := components[parts[2]][parts[3]]; !ok {
					t.Errorf("unresolved OpenAPI reference %q", reference)
				}
			}
			for _, child := range value {
				visit(child)
			}
		case []any:
			for _, child := range value {
				visit(child)
			}
		}
	}
	for _, bucket := range components {
		for _, component := range bucket {
			visit(component)
		}
	}
	for _, pathItem := range paths {
		for _, operation := range pathItem {
			visit(operation)
		}
	}
}

func openAPIMap(t *testing.T, value any) map[string]any {
	t.Helper()
	converted, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI value has type %T, want object", value)
	}
	return converted
}

func containsOpenAPIValue(value any, want string) bool {
	values, ok := value.([]any)
	if !ok {
		return false
	}
	for _, item := range values {
		if item == want {
			return true
		}
	}
	return false
}

func containsSecurityRequirement(value any, want string) bool {
	requirements, ok := value.([]any)
	if !ok {
		return false
	}
	for _, item := range requirements {
		requirement, ok := item.(map[string]any)
		if ok {
			if _, exists := requirement[want]; exists {
				return true
			}
		}
	}
	return false
}
