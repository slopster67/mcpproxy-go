package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ProtectedResourceMetadata represents RFC 9728 Protected Resource Metadata
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	ResourceName           string   `json:"resource_name,omitempty"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
}

// OAuthServerMetadata represents RFC 8414 OAuth Authorization Server Metadata
type OAuthServerMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	ScopesSupported       []string `json:"scopes_supported,omitempty"`
	GrantTypesSupported   []string `json:"grant_types_supported,omitempty"`
	RegistrationEndpoint  string   `json:"registration_endpoint,omitempty"`

	// grantTypesPresent records that the document carried grant_types_supported,
	// even as an empty list (an empty list is not the same as an absent field).
	grantTypesPresent bool
}

// BuildRFC8414MetadataURLs constructs OAuth Authorization Server Metadata URLs per RFC 8414.
//
// RFC 8414 Section 3.1 specifies that when the issuer URL contains a path component,
// the well-known path should be inserted between the host and the path:
//
//	https://example.com/path → https://example.com/.well-known/oauth-authorization-server/path
//
// Some servers instead publish it with the well-known path appended:
//
//	https://example.com/path → https://example.com/path/.well-known/oauth-authorization-server
//
// This function returns both variants to try, with RFC 8414 compliant path first.
//
// For URLs without a path:
//
//	https://example.com → https://example.com/.well-known/oauth-authorization-server
func BuildRFC8414MetadataURLs(authServerURL string) []string {
	u, err := url.Parse(authServerURL)
	if err != nil {
		// Fallback to simple concatenation if URL parsing fails
		return []string{authServerURL + "/.well-known/oauth-authorization-server"}
	}

	// Clean the path (remove trailing slash)
	path := strings.TrimSuffix(u.Path, "/")

	// Base URL without path
	baseURL := fmt.Sprintf("%s://%s", u.Scheme, u.Host)

	var urls []string

	if path == "" || path == "/" {
		// No path - simple case
		urls = append(urls, baseURL+"/.well-known/oauth-authorization-server")
	} else {
		// Has path - RFC 8414 says insert .well-known between host and path
		// Example: https://auth.smithery.ai/googledrive
		//       → https://auth.smithery.ai/.well-known/oauth-authorization-server/googledrive
		rfc8414URL := baseURL + "/.well-known/oauth-authorization-server" + path
		urls = append(urls, rfc8414URL)

		// Also try the path-appended form some servers publish
		// Example: https://auth.smithery.ai/googledrive/.well-known/oauth-authorization-server
		appendedURL := strings.TrimSuffix(authServerURL, "/") + "/.well-known/oauth-authorization-server"
		urls = append(urls, appendedURL)

		// Also try base URL without path suffix for servers like Cloudflare that host
		// metadata at the root level regardless of the MCP server path
		// Example: https://logs.mcp.cloudflare.com/mcp
		//       → https://logs.mcp.cloudflare.com/.well-known/oauth-authorization-server
		baseOnlyURL := baseURL + "/.well-known/oauth-authorization-server"
		urls = append(urls, baseOnlyURL)
	}

	return urls
}

// discoverAuthServerURL is DiscoverAuthServerURL with an injectable Protected
// Resource Metadata fetcher, so the preflight can read PRM through the discovery cache.
func discoverAuthServerURL(env Env, serverURL string, timeout time.Duration, fetchPRM func(prmURL string) (*ProtectedResourceMetadata, error)) string {
	logger := zap.L().Named("oauth.discovery")

	// First, make a preflight request to get the WWW-Authenticate header with resource_metadata
	client := env.client(timeout)
	request, err := http.NewRequestWithContext(env.ctx(), http.MethodPost, serverURL, strings.NewReader("{}"))
	if err != nil {
		return ""
	}
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	if err != nil {
		logger.Debug("Preflight request failed for auth server discovery",
			zap.String("server_url", logSafeURL(serverURL)),
			logSafeErrorField(err))
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		logger.Debug("Server did not return 401, cannot discover auth server",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.Int("status_code", resp.StatusCode))
		return ""
	}

	// Extract resource_metadata URL from WWW-Authenticate header
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	metadataURL := ExtractResourceMetadataURL(wwwAuth)
	if metadataURL == "" {
		// Try constructing PRM URL using RFC 9728 pattern
		u, err := url.Parse(serverURL)
		if err != nil {
			return ""
		}
		path := strings.TrimSuffix(u.Path, "/")
		baseURL := fmt.Sprintf("%s://%s", u.Scheme, u.Host)
		if path != "" {
			metadataURL = baseURL + "/.well-known/oauth-protected-resource" + path
		} else {
			metadataURL = baseURL + "/.well-known/oauth-protected-resource"
		}
		logger.Debug("Constructed PRM URL from server URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("prm_url", logSafeURL(metadataURL)))
	}

	// Fetch Protected Resource Metadata
	metadata, err := fetchPRM(metadataURL)
	if err != nil {
		logger.Debug("Failed to fetch Protected Resource Metadata",
			zap.String("metadata_url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return ""
	}

	// Return first authorization server
	if len(metadata.AuthorizationServers) > 0 {
		authServer := metadata.AuthorizationServers[0]
		logger.Info("Discovered OAuth authorization server from PRM",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("auth_server", logSafeURL(authServer)))
		return authServer
	}

	logger.Debug("PRM has no authorization_servers",
		zap.String("server_url", logSafeURL(serverURL)))
	return ""
}

// ExtractResourceMetadataURL parses WWW-Authenticate header to extract resource_metadata URL
// Format: Bearer error="invalid_request", resource_metadata="https://..."
func ExtractResourceMetadataURL(wwwAuthHeader string) string {
	// Look for resource_metadata parameter
	if !strings.Contains(wwwAuthHeader, "resource_metadata") {
		return ""
	}

	// Split on resource_metadata=" to find the URL
	parts := strings.Split(wwwAuthHeader, "resource_metadata=\"")
	if len(parts) < 2 {
		return ""
	}

	// Find the closing quote
	endIdx := strings.Index(parts[1], "\"")
	if endIdx == -1 {
		return ""
	}

	return parts[1][:endIdx]
}

// discoverProtectedResourceMetadata is DiscoverProtectedResourceMetadata on
// env's transport.
func discoverProtectedResourceMetadata(env Env, metadataURL string, timeout time.Duration) (*ProtectedResourceMetadata, error) {
	logger := zap.L().Named("oauth.discovery")

	ctx, cancel := context.WithTimeout(env.ctx(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	// TRACE: Log HTTP request details (using standard logging function for consistent redaction)
	LogOAuthRequest(logger, req.Method, metadataURL, req.Header)

	startTime := time.Now()
	client := env.client(timeout)
	resp, err := client.Do(req)
	elapsed := time.Since(startTime)

	if err != nil {
		logger.Debug("❌ HTTP Request failed",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err),
			zap.Duration("elapsed", elapsed))
		return nil, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer resp.Body.Close()

	// TRACE: Log HTTP response details (using standard logging function for consistent redaction)
	LogOAuthResponse(logger, resp.StatusCode, resp.Header, elapsed)

	if resp.StatusCode != http.StatusOK {
		logger.Debug("⚠️ Non-200 status code from metadata endpoint",
			zap.String("url", logSafeURL(metadataURL)),
			zap.Int("status_code", resp.StatusCode))
		return nil, fmt.Errorf("metadata endpoint returned %d", resp.StatusCode)
	}

	var metadata ProtectedResourceMetadata
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		logger.Debug("❌ Failed to parse JSON response",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}

	// TRACE: Log parsed metadata
	logger.Debug("✅ Successfully parsed Protected Resource Metadata",
		zap.String("url", logSafeURL(metadataURL)),
		zap.String("resource", logSafeURL(metadata.Resource)),
		zap.String("resource_name", metadata.ResourceName),
		zap.Strings("scopes_supported", metadata.ScopesSupported),
		zap.Strings("authorization_servers", logSafeURLs(metadata.AuthorizationServers)),
		zap.Strings("bearer_methods_supported", metadata.BearerMethodsSupported))

	// Log resource discovery for RFC 8707 auto-detection
	if metadata.Resource != "" {
		logger.Info("Protected Resource Metadata discovered",
			zap.String("resource", logSafeURL(metadata.Resource)),
			zap.Strings("scopes", metadata.ScopesSupported),
			zap.Strings("auth_servers", logSafeURLs(metadata.AuthorizationServers)))
	}

	return &metadata, nil
}

// cachedPRM fetches Protected Resource Metadata through the discovery cache:
// the scope preflight, the auth-server discovery and the
// resource auto-detection all read the same document.
func cachedPRM(env Env, serverURL string, ov discoveryOverrides, prmURL string, timeout time.Duration) (*ProtectedResourceMetadata, error) {
	return cachedDiscover(makeDiscoveryKey("prm", serverURL, ov, prmURL), serverURL,
		func() (*ProtectedResourceMetadata, error) {
			return discoverProtectedResourceMetadata(env, prmURL, timeout)
		})
}

// findWorkingMetadataDoc is FindWorkingMetadataURL that also returns the parsed
// document it validated, so callers need no second fetch.
func findWorkingMetadataDoc(env Env, serverURL, expectedIssuer string, ov discoveryOverrides, timeout time.Duration) (string, *asMetadataDoc, error) {
	logger := zap.L().Named("oauth.discovery")
	var lastErr error
	candidates := BuildRFC8414MetadataURLs(serverURL)
	if issuer, err := url.Parse(serverURL); err == nil && issuer.Host != "" {
		origin := issuer.Scheme + "://" + issuer.Host
		path := strings.TrimSuffix(issuer.EscapedPath(), "/")
		candidates = append(candidates, origin+path+"/.well-known/openid-configuration")
		if path != "" {
			candidates = append(candidates, origin+"/.well-known/openid-configuration"+path)
		}
	}
	for _, metadataURL := range candidates {
		raw, err := httpFetchRaw(env, metadataURL, timeout)
		if err != nil {
			lastErr = err
			logger.Debug("Metadata URL validation failed",
				zap.String("metadata_url", logSafeURL(metadataURL)),
				logSafeErrorField(err))
			continue
		}
		doc, err := parseASMetadataDoc(raw)
		if err != nil {
			lastErr = err
			continue
		}
		if expectedIssuer != "" && strings.TrimSuffix(doc.meta.Issuer, "/") != strings.TrimSuffix(expectedIssuer, "/") {
			return "", nil, fmt.Errorf("discovered OAuth metadata issuer does not match the advertised authorization server")
		}
		if doc.meta.Issuer == "" ||
			(doc.meta.AuthorizationEndpoint == "" && ov.authz == "") ||
			(doc.meta.TokenEndpoint == "" && ov.token == "") {
			lastErr = fmt.Errorf("metadata missing required fields")
			continue
		}
		logger.Info("Found working OAuth metadata URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("metadata_url", logSafeURL(metadataURL)),
			zap.String("issuer", doc.meta.Issuer))
		return metadataURL, doc, nil
	}
	return "", nil, fmt.Errorf("no working metadata URL found for %s: %w", logSafeURL(serverURL), lastErr)
}

// refreshGrantWarned records the servers already warned about.
var refreshGrantWarned sync.Map

// warnIfNoRefreshGrant logs one Warn per server per process when the AS metadata
// publishes grant_types_supported without refresh_token. An absent field is not
// a warning: RFC 8414 says the default is authorization_code + implicit and many
// servers simply omit it.
func warnIfNoRefreshGrant(logger *zap.Logger, serverName string, meta *OAuthServerMetadata) {
	if meta == nil || (len(meta.GrantTypesSupported) == 0 && !meta.grantTypesPresent) {
		return
	}
	for _, g := range meta.GrantTypesSupported {
		if g == "refresh_token" {
			return
		}
	}
	if _, loaded := refreshGrantWarned.LoadOrStore(serverName, struct{}{}); loaded {
		return
	}
	logger.Warn("Authorization server does not list refresh_token in grant_types_supported; access tokens cannot be refreshed and logins will expire",
		zap.String("server", serverName),
		zap.Strings("grant_types_supported", meta.GrantTypesSupported))
}
