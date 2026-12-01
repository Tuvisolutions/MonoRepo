package mailer

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeProviders struct {
	t               *testing.T
	baseURL         string
	mux             *http.ServeMux
	googleTokenHits atomic.Int32
	zohoTokenHits   atomic.Int32
	lastZohoRegion  atomic.Value
}

func newFakeProviders(t *testing.T) *fakeProviders {
	t.Helper()
	f := &fakeProviders{t: t, mux: http.NewServeMux()}
	f.mux.HandleFunc("/google/token", func(w http.ResponseWriter, r *http.Request) {
		f.googleTokenHits.Add(1)
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "form", http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("client_id") != "cid" || r.PostForm.Get("client_secret") != "csecret" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		switch r.PostForm.Get("refresh_token") {
		case "good":
			writeJSON(w, http.StatusOK, map[string]any{"access_token": "g-access", "expires_in": 3599, "token_type": "Bearer"})
		case "revoked":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "Token has been expired or revoked."})
		case "down":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		}
	})
	f.mux.HandleFunc("/zaccounts/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/oauth/v2/token") {
			http.NotFound(w, r)
			return
		}
		f.zohoTokenHits.Add(1)
		f.lastZohoRegion.Store(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/zaccounts/"), "/oauth/v2/token"))
		_ = r.ParseForm()
		switch r.PostForm.Get("refresh_token") {
		case "good":
			writeJSON(w, http.StatusOK, map[string]any{"access_token": "z-access", "expires_in": 3600, "api_domain": "https://www.zohoapis.com"})
		default:
			// Zoho reports token errors with HTTP 200.
			writeJSON(w, http.StatusOK, map[string]string{"error": "invalid_code"})
		}
	})
	f.baseURL = "https://fake.test"
	return f
}

// muxTransport serves requests in-process through the fake mux, so tests need
// no listening socket.
type muxTransport struct{ handler http.Handler }

func (m muxTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	recorder := httptest.NewRecorder()
	m.handler.ServeHTTP(recorder, r)
	resp := recorder.Result()
	resp.Request = r
	return resp, nil
}

func (f *fakeProviders) client() *Client {
	base := f.baseURL
	return NewWithEndpoints(&http.Client{Transport: muxTransport{handler: f.mux}}, Endpoints{
		GoogleTokenURL: base + "/google/token",
		GmailAPIBase:   base + "/gmail/v1",
		ZohoAccounts:   func(region string) string { return base + "/zaccounts/" + region },
		ZohoMail:       func(region string) string { return base + "/zmail/" + region },
	})
}

// gmail registers a Gmail API handler that requires the fake bearer token.
func (f *fakeProviders) gmail(pattern string, handler http.HandlerFunc) {
	f.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer g-access" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": 401, "message": "bad token"}})
			return
		}
		handler(w, r)
	})
}

// zoho registers a Zoho Mail API handler that requires the fake token.
func (f *fakeProviders) zoho(pattern string, handler http.HandlerFunc) {
	f.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Zoho-oauthtoken z-access" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"status": map[string]any{"code": 401, "description": "Invalid Input"},
				"data":   map[string]any{"errorCode": "INVALID_OAUTHTOKEN"},
			})
			return
		}
		handler(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeRaw(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func gmailAccount() Account {
	return Account{
		Provider: ProviderGmail,
		Email:    "sales@example.com",
		FromName: "Ana Sales",
		ReplyTo:  "replies@example.com",
		Creds:    Credentials{ClientID: "cid", ClientSecret: "csecret", RefreshToken: "good"},
	}
}

func zohoAccount() Account {
	return Account{
		Provider:          ProviderZoho,
		Email:             "team@zylker.com",
		Region:            "com.au",
		Creds:             Credentials{ClientID: "zid", ClientSecret: "zsecret", RefreshToken: "good"},
		ZohoAccountID:     "2560636000000008002",
		ZohoInboxFolderID: "2560636000000008014",
	}
}
