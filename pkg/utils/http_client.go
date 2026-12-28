package utils

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
)

// maxResponseHeaderBytes bounds the headers a channel may answer with.
const maxResponseHeaderBytes = 64 << 10

// ClientTimeout backs up the deadline of each request to a channel or on-call
// provider.
const ClientTimeout = 30 * time.Second

// CreateHTTPClient creates an HTTP client with optional proxy support. Callers
// set a shorter deadline for each send on the request; the client's own
// timeout only backs it up.
func CreateHTTPClient(proxyConfig config.ProxyConfig, useProxy bool) *http.Client {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: false,
		},
		// The channels build a client for each incident, so a kept-alive
		// connection would never be used again and would stay open.
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}

	// Configure proxy if enabled and URL is provided
	if useProxy && proxyConfig.URL != "" {
		proxyURL, err := url.Parse(proxyConfig.URL)
		if err == nil {
			// Set proxy authentication if provided
			if proxyConfig.Username != "" && proxyConfig.Password != "" {
				proxyURL.User = url.UserPassword(proxyConfig.Username, proxyConfig.Password)
			}
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	}

	return &http.Client{
		Transport: transport,
		Timeout:   ClientTimeout,
	}
}
