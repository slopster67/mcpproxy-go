package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/slopster67/mcpproxy-go/internal/config"
	"github.com/slopster67/mcpproxy-go/internal/contracts"
	"github.com/slopster67/mcpproxy-go/internal/oauth"
	"go.uber.org/zap"
)

func TestQuickOAuthMetadataOverrides(t *testing.T) {
	t.Setenv("HEADLESS", "1")
	for _, tc := range []struct {
		name      string
		explicit  bool
		automatic bool
		endpoints bool
		invalid   bool
	}{
		{name: "explicit OIDC metadata", explicit: true},
		{name: "automatic OIDC discovery", automatic: true},
		{name: "endpoints with discovery unavailable", endpoints: true},
		{name: "endpoints take precedence over metadata", explicit: true, endpoints: true},
		{name: "invalid explicit metadata", explicit: true, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var base string
			tokenRequests := make(chan url.Values, 1)
			const metadataPath = "/api/mcp/auth/.well-known/openid-configuration"
			prefix := "/discovered"
			if tc.endpoints {
				prefix = "/configured"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/mcp":
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/resource"`, base))
					w.WriteHeader(http.StatusUnauthorized)
				case "/resource":
					json.NewEncoder(w).Encode(map[string]any{
						"resource":              base + "/api/mcp",
						"authorization_servers": []string{base + "/api/mcp/auth"},
						"scopes_supported":      []string{"read"},
					})
				case metadataPath:
					if !tc.explicit && !tc.automatic {
						http.NotFound(w, r)
						return
					}
					token := base + "/discovered/token"
					if tc.invalid {
						token = ""
					}
					json.NewEncoder(w).Encode(map[string]string{
						"issuer":                 base + "/api/mcp/auth",
						"authorization_endpoint": base + "/discovered/authorize",
						"token_endpoint":         token,
						"registration_endpoint":  base + "/discovered/register",
					})
				case prefix + "/register":
					if tc.invalid {
						t.Error("attempted registration with invalid metadata")
					}
					if r.Method != http.MethodPost {
						t.Errorf("registration method = %s", r.Method)
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"client_id":"fixture-client"}`)
				case prefix + "/token":
					if err := r.ParseForm(); err != nil {
						t.Errorf("parse token request: %v", err)
					}
					tokenRequests <- r.PostForm
					fmt.Fprint(w, `{"access_token":"fixture-token","token_type":"Bearer"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			base = server.URL

			settings := &config.OAuthConfig{}
			if tc.explicit {
				settings.AuthServerMetadataURL = base + metadataPath
			}
			if tc.endpoints {
				settings.AuthorizationEndpoint = base + prefix + "/authorize"
				settings.TokenEndpoint = base + prefix + "/token"
				settings.RegistrationEndpoint = base + prefix + "/register"
			}
			name := strings.ReplaceAll(t.Name(), "/", "-")
			c, err := NewClient(name, &config.ServerConfig{
				Name: name, URL: base + "/api/mcp", Protocol: "http", OAuth: settings,
			}, zap.NewNop(), nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			t.Cleanup(func() {
				cancel()
				deadline := time.Now().Add(time.Second)
				for oauth.IsManualFlowActive(name) && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				_ = c.Disconnect()
				_ = oauth.GetGlobalCallbackManager().StopCallbackServer(name)
			})

			result, err := c.StartOAuthFlowQuick(ctx)
			if tc.invalid {
				var flowErr *contracts.OAuthFlowError
				if !errors.As(err, &flowErr) || flowErr.ErrorType != "oauth_metadata_invalid" {
					t.Fatalf("expected invalid metadata error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			authURL, err := url.Parse(result.AuthURL)
			if err != nil {
				t.Fatal(err)
			}
			if authURL.Path != prefix+"/authorize" || authURL.Query().Get("client_id") != "fixture-client" ||
				authURL.Query().Get("code_challenge_method") != "S256" {
				t.Fatalf("unexpected authorization URL %s", authURL)
			}
			query := authURL.Query()
			callback, err := url.Parse(query.Get("redirect_uri"))
			if err != nil {
				t.Fatal(err)
			}
			callback.RawQuery = url.Values{"state": {query.Get("state")}, "code": {"fixture-code"}}.Encode()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("callback status = %d", resp.StatusCode)
			}
			select {
			case form := <-tokenRequests:
				if form.Get("code") != "fixture-code" || form.Get("code_verifier") == "" {
					t.Fatalf("unexpected token exchange form %v", form)
				}
			case <-ctx.Done():
				t.Fatal("configured token endpoint did not receive the code exchange")
			}
		})
	}
}
