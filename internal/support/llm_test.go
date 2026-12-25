package support

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDetectIntent(t *testing.T) {
	for _, tt := range []struct {
		question string
		want     string
	}{
		{"Where is my order?", "where_is_order"},
		{"What is the status and why is it late?", "where_is_order"},
		{"Why is delivery taking so long?", "why_late"},
		{"Can you help me?", "other"},
	} {
		if got := detectIntent(tt.question); got != tt.want {
			t.Errorf("detectIntent(%q) = %q, want %q", tt.question, got, tt.want)
		}
	}
}

func TestOtherIntentIncludesKnownETA(t *testing.T) {
	for _, test := range []struct {
		status     string
		etaSeconds int64
		want       string
	}{
		{"PICKED_UP", 7 * 60, "about 7 minutes"},
		{"DELIVERED", 0, "delivered"},
		{"CANCELLED", 0, "no delivery ETA applies"},
	} {
		answer := templateAnswer("other", OrderFacts{Status: test.status}, ETAFacts{
			Known: true, ETASeconds: test.etaSeconds,
		}, DelayClassification{})
		if !strings.Contains(answer, test.want) || strings.Contains(answer, "not available") {
			t.Errorf("%s answer does not handle known ETA: %q", test.status, answer)
		}
	}
}

func TestValidLLMAnswerRejectsUnfoundedStatusAndETA(t *testing.T) {
	eta := ETAFacts{Known: true, ETASeconds: 7 * 60}
	delay := DelayClassification{Reason: "NONE"}
	for _, answer := range []string{
		"Your order was delivered.", "It should arrive in 8 minutes.", "It was cancelled.",
	} {
		if validLLMAnswer(answer, "PICKED_UP", eta, delay) {
			t.Errorf("validLLMAnswer(%q) = true, want false", answer)
		}
	}
	if !validLLMAnswer("Your order was picked up and should arrive in 7 minutes.", "PICKED_UP", eta, delay) {
		t.Fatal("valid status and ETA answer was rejected")
	}
	if validLLMAnswer("The ETA is in 7 minutes.", "READY", ETAFacts{}, delay) {
		t.Fatal("answer with invented ETA was accepted")
	}
}

func TestOpenAIClientSendsFactsAndQuestionSeparatelyLabeled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("completion request used an unexpected endpoint or authorization header")
		}
		var payload struct {
			Model       string  `json:"model"`
			Temperature float64 `json:"temperature"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.Model != "test-model" || payload.Temperature != 0 || len(payload.Messages) != 2 ||
			payload.Messages[0].Role != "system" ||
			!strings.Contains(payload.Messages[1].Content, "FACTS:") ||
			!strings.Contains(payload.Messages[1].Content, "QUESTION:\nWhere is it?") {
			t.Errorf("unexpected completion payload: %+v", payload)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Your order is picked up."}}]}`))
	}))
	defer server.Close()

	answer, err := NewOpenAIClient(time.Second).Rewrite(
		context.Background(), server.URL+"/v1", "test-key", "test-model",
		map[string]string{"status": "PICKED_UP"}, "Where is it?",
	)
	if err != nil || answer != "Your order is picked up." {
		t.Fatalf("Rewrite() = %q, %v", answer, err)
	}
}
