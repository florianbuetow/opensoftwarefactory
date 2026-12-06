package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestChatReportsProviderErrorText checks that the reason a provider gives for refusing a
// request reaches the run error in every shape providers answer with: the OpenAI error
// object, a plain string (LM Studio), and a body that is not JSON.
func TestChatReportsProviderErrorText(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"object":           {`{"error":{"message":"bad model"}}`, "llm gateway: 400 Bad Request: bad model"},
		"object_with_code": {`{"error":{"code":"timeout","message":"pasted prompt verification timed out"}}`, "llm gateway: 400 Bad Request: [timeout] pasted prompt verification timed out"},
		"object_code_only": {`{"error":{"code":"timeout"}}`, "llm gateway: 400 Bad Request: timeout"},
		"object_same_code": {`{"error":{"code":"bad_request","message":"bad_request"}}`, "llm gateway: 400 Bad Request: bad_request"},
		"string":           {`{"error":"The oMLX adapter does not support assistant response prefill."}`, "llm gateway: 400 Bad Request: The oMLX adapter does not support assistant response prefill."},
		"whitespace":       {`{"error":"   "}`, `llm gateway: 400 Bad Request: {"error":"   "}`},
		"text":             {"upstream refused\n", "llm gateway: 400 Bad Request: upstream refused"},
		"empty":            {"", "llm gateway: 400 Bad Request"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			_, err := chat(context.Background(), srv.Client(), srv.URL, &chatRequest{Model: "m"})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
