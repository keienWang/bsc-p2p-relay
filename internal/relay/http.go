// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
)

func isLiteralLoopback(host string) bool {
	// The API defaults and most local observations use these exact hosts.
	// Keep the standard parser for every alternative spelling and address.
	switch host {
	case "127.0.0.1", "::1":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func LoopbackAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if !isLiteralLoopback(host) {
		return errors.New("HTTP API must bind to a literal loopback IP in this milestone")
	}
	return nil
}
func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type apiErrorEnvelope struct {
	Error string `json:"error"`
}

func apiError(w http.ResponseWriter, status int, message string) {
	jsonResponse(w, status, apiErrorEnvelope{Error: message})
}

var (
	errTransactionEnvelope = errors.New("invalid JSON request")
	errTransactionTrailing = errors.New("exactly one JSON object is required")
)

// decodeTransactionRequest checks the envelope before any hex decode or Relay
// admission. The generic struct decoder silently lets a repeated name replace
// the previous value, including case-folded and escaped spellings.
func decodeTransactionRequest(body io.Reader) (string, error) {
	var raw string
	dec := json.NewDecoder(body)
	if first, err := dec.Token(); err != nil || first != json.Delim('{') {
		return "", errTransactionEnvelope
	}
	if dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || !strings.EqualFold(key, "raw_tx") || dec.Decode(&raw) != nil || dec.More() {
			return "", errTransactionEnvelope
		}
	}
	if last, err := dec.Token(); err != nil || last != json.Delim('}') {
		return "", errTransactionEnvelope
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errTransactionTrailing
	}
	return raw, nil
}

func (n *Node) Handler() http.Handler {
	return n.httpHandler(false)
}

// ObservationHandler exposes health, readiness, and stats without accepting
// transaction submissions. It does not change the P2P protocol.
func (n *Node) ObservationHandler() http.Handler {
	return n.httpHandler(true)
}

func (n *Node) httpHandler(observeOnly bool) http.Handler {
	slots := make(chan struct{}, 8)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if host != "localhost" && !isLiteralLoopback(host) {
			apiError(w, 403, "invalid local Host header")
			return
		}
		if r.Header.Get("Origin") != "" {
			apiError(w, 403, "browser-origin requests are not allowed")
			return
		}
		switch r.URL.Path {
		case "/healthz", "/readyz":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				apiError(w, 405, "GET required")
				return
			}
			health := n.Health()
			status := 200
			if r.URL.Path == "/readyz" && health.ReadyPeers == 0 {
				status = 503
			}
			jsonResponse(w, status, health)
		case "/v1/stats":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				apiError(w, 405, "GET required")
				return
			}
			jsonResponse(w, 200, n.Stats())
		case "/v1/transactions":
			if observeOnly {
				apiError(w, http.StatusForbidden, "transaction submission is disabled in observation mode")
				return
			}
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				apiError(w, 405, "POST required")
				return
			}
			if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
				apiError(w, 415, "application/json required")
				return
			}
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			default:
				n.stats.concurrencyRejected.Add(1)
				apiError(w, 429, "too many concurrent requests")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 2*MaxRawTransaction+1024)
			defer r.Body.Close()
			rawHex, err := decodeTransactionRequest(r.Body)
			if err == errTransactionTrailing {
				apiError(w, 400, "exactly one JSON object is required")
				return
			}
			if err != nil {
				apiError(w, 400, "invalid JSON request")
				return
			}
			if !strings.HasPrefix(rawHex, "0x") {
				apiError(w, 400, "raw_tx must be 0x-prefixed hex")
				return
			}
			raw, err := hex.DecodeString(rawHex[2:])
			if err != nil {
				apiError(w, 400, "invalid transaction hex")
				return
			}
			result, err := n.Submit(raw)
			if err != nil {
				status := 400
				if errors.Is(err, ErrNoPeers) || errors.Is(err, ErrNodeClosed) {
					status = 503
				}
				if errors.Is(err, ErrCacheFull) || errors.Is(err, ErrQueuesFull) || errors.Is(err, ErrAdmissionExpired) {
					status = 429
				}
				apiError(w, status, err.Error())
				return
			}
			jsonResponse(w, 202, result)
		default:
			apiError(w, 404, "not found")
		}
	})
}
