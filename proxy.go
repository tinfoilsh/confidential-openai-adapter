package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"

	tinfoil "github.com/tinfoilsh/tinfoil-go"
)

const maxRequestBody = 8 << 20

const (
	modelsPath   = "/v1/models"
	maxModelList = 1 << 20
)

const (
	userCacheSecretField = "user_cache_secret"
	promptCacheKeyField  = "prompt_cache_key"
)

// requestedModel is the context key of the model that a forwarded request
// names.
type requestedModel struct{}

type adapter struct {
	proxy *httputil.ReverseProxy
	// models is where the gateway lists the models that it serves.
	models string
	root   []byte
}

// newAdapter serves the gateway at gateway through sealing, the gateway
// client's transport.
func newAdapter(sealing http.RoundTripper, gateway *url.URL, root []byte) http.Handler {
	a := &adapter{proxy: newProxy(gateway, sealing), models: gateway.Scheme + "://" + gateway.Host + modelsPath, root: root}
	a.proxy.ErrorHandler = a.fail
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.HandleFunc("GET "+modelsPath, a.list)
	mux.HandleFunc("POST /v1/", a.forward)
	return mux
}

func newProxy(gateway *url.URL, sealing http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = gateway.Scheme, gateway.Host, gateway.Host
			// The SDK sets routing and encryption headers; discard caller-supplied values.
			for name := range pr.Out.Header {
				if strings.HasPrefix(name, "X-Tinfoil-") {
					pr.Out.Header.Del(name)
				}
			}
		},
		Transport:     sealing,
		FlushInterval: -1,
	}
}

// fail answers a request that the gateway client did not complete. The
// client refuses a request for a model that the gateway does not serve, which
// is answered with the models that it serves, and a request that it does not
// send as it is, which is answered with the client's reason. Any other
// failure is the gateway's.
func (a *adapter) fail(w http.ResponseWriter, r *http.Request, err error) {
	var refused *tinfoil.Error
	if !errors.As(err, &refused) || !errors.Is(refused, tinfoil.ErrConfiguration) {
		slog.Error("upstream failed", "path", r.URL.Path, "error", err)
		writeError(w, http.StatusBadGateway, "gateway unavailable")
		return
	}
	if want, named := r.Context().Value(requestedModel{}).(string); named {
		if models, err := a.served(r.Context()); err == nil && !slices.Contains(models, want) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("unknown model %q: this endpoint serves %s", want, strings.Join(models, ", ")))
			return
		}
	}
	writeError(w, http.StatusBadRequest, refused.Err.Error())
}

func (a *adapter) forward(w http.ResponseWriter, r *http.Request) {
	// The gateway validates the key.
	apiKey := r.Header.Get("Authorization")
	if apiKey == "" {
		writeError(w, http.StatusUnauthorized, "missing API key")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body")
		return
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		writeError(w, http.StatusBadRequest, "body must be a JSON object")
		return
	}
	if raw, err = a.scopeCache(body, raw, r.URL.Path, apiKey); err != nil {
		writeError(w, http.StatusBadRequest, "could not scope prompt cache")
		return
	}

	r.Header.Set("Content-Type", "application/json")
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	r.ContentLength = int64(len(raw))
	a.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestedModel{}, unquote(body["model"]))))
}

// list answers with the gateway's model list. The gateway client asks the
// gateway for it only with a request that carries no body.
func (a *adapter) list(w http.ResponseWriter, r *http.Request) {
	r.Body, r.ContentLength, r.TransferEncoding = http.NoBody, 0, nil
	a.proxy.ServeHTTP(w, r)
}

// scopeCache sets a per-API-key cache secret, split by prompt_cache_key when
// given; the SDK derives cache_salt from it. Limited to prefix-cache paths.
func (a *adapter) scopeCache(body map[string]json.RawMessage, raw []byte, path, apiKey string) ([]byte, error) {
	if !strings.HasSuffix(path, "/completions") && !strings.HasSuffix(path, "/responses") {
		return raw, nil
	}
	mac := hmac.New(sha256.New, a.root)
	mac.Write([]byte(apiKey))
	if key := unquote(body[promptCacheKeyField]); key != "" {
		mac = hmac.New(sha256.New, mac.Sum(nil))
		mac.Write([]byte(key))
	}
	body[userCacheSecretField] = json.RawMessage(`"` + hex.EncodeToString(mac.Sum(nil)) + `"`)
	return json.Marshal(body)
}

// served lists the models that the gateway serves.
func (a *adapter) served(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.models, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.proxy.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model list: status %d", resp.StatusCode)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxModelList)).Decode(&list); err != nil {
		return nil, err
	}
	models := make([]string, len(list.Data))
	for i, model := range list.Data {
		models[i] = model.ID
	}
	return models, nil
}

func writeError(w http.ResponseWriter, status int, message string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": kind},
	})
}

func unquote(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
