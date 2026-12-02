// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIErrorEnvelopeBytes(t *testing.T) {
	for _, message := range []string{"", "too many concurrent requests", "quotes \" and <tag>\n携带数据"} {
		response := httptest.NewRecorder()
		apiError(response, http.StatusTooManyRequests, message)
		legacy, err := json.Marshal(map[string]string{"error": message})
		if err != nil {
			t.Fatal(err)
		}
		if got := response.Body.String(); got != string(legacy)+"\n" {
			t.Fatalf("response body = %q; want %q", got, string(legacy)+"\n")
		}
		headers := response.Result().Header
		if response.Code != http.StatusTooManyRequests || headers.Get("Content-Type") != "application/json" ||
			headers.Get("Cache-Control") != "no-store" || headers.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("unexpected status or headers: %d %v", response.Code, headers)
		}
	}
}

// A valid local request that gets an application-level 404 without touching
// transaction admission. Each operation includes a fresh ResponseRecorder.
func BenchmarkHTTPApplicationRejection(b *testing.B) {
	handler := (&Node{}).Handler()
	req := httptest.NewRequest(http.MethodGet, "http://localhost/missing", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusNotFound {
			b.Fatal(response.Code)
		}
	}
}
