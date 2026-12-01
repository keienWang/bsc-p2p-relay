// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPTransactionEnvelopeDoesNotAdmitAmbiguousInput(t *testing.T) {
	raw := `"0x` + hex.EncodeToString(rawFixture(t, fixtureTx(t, 56, 0, false))) + `"`
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"duplicate", `{"raw_tx":"0xzz","raw_tx":` + raw + `}`, 400},
		{"duplicate folded", `{"RAW_TX":null,"raw_tx":` + raw + `}`, 400},
		{"duplicate escaped", `{"raw_tx":` + raw + `,"raw_\u0074x":` + raw + `}`, 400},
		{"unknown after valid", `{"raw_tx":` + raw + `,"note":"ignored"}`, 400},
		{"trailing value", `{"raw_tx":` + raw + `} {}`, 400},
		{"bare null", `null`, 400},
		{"missing value", `{}`, 400},
		{"invalid value", `{"raw_tx":123}`, 400},
		{"truncated object", `{"raw_tx":` + raw, 400},
		{"canonical", `{"raw_tx":` + raw + `}`, 202},
		{"single folded field", `{"RAW_TX":` + raw + `}`, 202},
		{"single escaped field", `{"raw_\u0074x":` + raw + `}  `, 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := bareNode(t)
			peer := addFakePeer(n, true, 1)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/transactions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			got := httptest.NewRecorder()
			n.Handler().ServeHTTP(got, req)
			if got.Code != tc.status {
				t.Errorf("status %d, want %d: %s", got.Code, tc.status, got.Body)
			}
			if tc.status == 400 {
				if ledger := n.Stats(); ledger.Submit != (SubmitStats{}) || len(peer.queue) != 0 {
					t.Errorf("malformed envelope reached submission: %+v queue=%d", ledger.Submit, len(peer.queue))
				}
			} else if len(peer.queue) != 1 {
				t.Error("valid envelope did not queue exactly one transaction")
			}
		})
	}
}
