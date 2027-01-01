package openai

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/url"
	"time"

	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"
)

// fixedBaseURL is the only host requests go to outside tests.
const fixedBaseURL = "https://api.openai.com/v1/"

// newResponses builds the SDK's Responses service. The service is built
// directly rather than through openai.NewClient, which reads OPENAI_* and
// proxy-related environment variables; here every option is explicit.
func newResponses(apiKey, baseURL string, rootCAs *x509.CertPool) (responses.ResponseService, error) {
	if baseURL == "" {
		baseURL = fixedBaseURL
	}
	if _, err := url.Parse(baseURL); err != nil {
		return responses.ResponseService{}, err
	}
	return responses.NewResponseService(
		option.WithHTTPClient(newHTTPClient(rootCAs)),
		option.WithBaseURL(baseURL),
		option.WithAPIKey(apiKey),
		option.WithMaxRetries(0),
	), nil
}

// newHTTPClient is the transport for OpenAI's host. It reads no proxy from the
// environment and never follows a redirect. rootCAs is nil outside tests,
// which means the system roots.
func newHTTPClient(rootCAs *x509.CertPool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if rootCAs != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12}
	}
	transport.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
