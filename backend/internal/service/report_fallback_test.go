package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fallbackAccountRepo struct {
	account *Account
	err     error
}

func (f *fallbackAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	return f.account, f.err
}

func newFallbackTestService(fallbackBaseURL string) *ReportService {
	return &ReportService{
		accountRepo: &fallbackAccountRepo{account: &Account{
			ID:          reportFallbackAccountID,
			Platform:    "deepseek",
			Credentials: map[string]any{"api_key": "sk-test"},
		}},
		fallbackBaseURL: fallbackBaseURL,
		fallbackModel:   reportFallbackModel,
		llm: &reportLLMClient{
			httpClient: &http.Client{},
		},
	}
}

func writeReportLLMError(t *testing.T, w http.ResponseWriter, status int, message string) {
	t.Helper()
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message},
	})
}

func writeReportLLMBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{"content": body},
		}},
	})
}

func TestCompleteCheckedReportFallsBackOnInputSensitive(t *testing.T) {
	var primaryCalls, fallbackCalls int
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls++
		writeReportLLMError(t, w, http.StatusUnprocessableEntity, "input new_sensitive (1026)")
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls++
		writeReportLLMBody(t, w, validDailyBody)
	}))
	defer fallback.Close()

	svc := newFallbackTestService(fallback.URL)
	body, warnings, err := svc.completeCheckedReport(context.Background(), &ReportLLMConfig{
		BaseURL: primary.URL,
		APIKey:  "primary-key",
		Model:   "MiniMax-M2.7",
	}, "system", "user", ReportTypeDaily, false)
	if err != nil {
		t.Fatalf("completeCheckedReport: %v", err)
	}
	if body != validDailyBody {
		t.Fatalf("body = %q, want fallback body", body)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if primaryCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls primary=%d fallback=%d, want 1/1", primaryCalls, fallbackCalls)
	}
}

func TestCompleteCheckedReportDoesNotFallbackOnOther422(t *testing.T) {
	var primaryCalls, fallbackCalls int
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls++
		writeReportLLMError(t, w, http.StatusUnprocessableEntity, "invalid request")
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls++
		writeReportLLMBody(t, w, validDailyBody)
	}))
	defer fallback.Close()

	svc := newFallbackTestService(fallback.URL)
	_, _, err := svc.completeCheckedReport(context.Background(), &ReportLLMConfig{
		BaseURL: primary.URL,
		APIKey:  "primary-key",
		Model:   "MiniMax-M2.7",
	}, "system", "user", ReportTypeDaily, false)
	if err == nil {
		t.Fatal("non-sensitive 422 should still fail")
	}
	if primaryCalls != 1 || fallbackCalls != 0 {
		t.Fatalf("calls primary=%d fallback=%d, want 1/0", primaryCalls, fallbackCalls)
	}
}

func TestCompleteCheckedReportQualityRetryStaysOnFallback(t *testing.T) {
	var primaryCalls, fallbackCalls int
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls++
		writeReportLLMError(t, w, http.StatusUnprocessableEntity, "input new_sensitive (1026)")
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls++
		if fallbackCalls == 1 {
			writeReportLLMBody(t, w, "今天做了很多事情")
			return
		}
		writeReportLLMBody(t, w, validDailyBody)
	}))
	defer fallback.Close()

	svc := newFallbackTestService(fallback.URL)
	body, _, err := svc.completeCheckedReport(context.Background(), &ReportLLMConfig{
		BaseURL: primary.URL,
		APIKey:  "primary-key",
		Model:   "MiniMax-M2.7",
	}, "system", "user", ReportTypeDaily, false)
	if err != nil {
		t.Fatalf("completeCheckedReport: %v", err)
	}
	if body != validDailyBody {
		t.Fatalf("body = %q, want fallback retry body", body)
	}
	if primaryCalls != 1 || fallbackCalls != 2 {
		t.Fatalf("calls primary=%d fallback=%d, want 1/2", primaryCalls, fallbackCalls)
	}
}
