package main

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const (
	servedModel  = "glm-5-3"
	outsideModel = "gpt-oss-120b"
	failingModel = "llama3-3-70b"
	unknownModel = "no-such-model"

	replicaLabel = "r0123456789abcdef0123456789abcdef"
	modelList    = `{"object":"list","data":[{"id":"glm-5-3","object":"model","context_window":131072},{"id":"gpt-oss-120b","object":"model"},{"id":"llama3-3-70b","object":"model"}]}`
)

// fakeGateway answers as the gateway does for the model list and for a
// replica pick, and records every request.
type fakeGateway struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
}

// newFakeGateway starts a gateway that lists three models and names a replica
// under a project outside the inference registry for outsideModel, fails for
// failingModel and knows no other model. The process-wide HTTP transport
// trusts its certificate until the test ends, as the gateway client fetches
// with the process's settings.
func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{}
	g.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.requests, g.bodies = append(g.requests, r), append(g.bodies, string(body))
		g.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == modelsPath:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, modelList)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/replica-attestation"):
			switch r.Header.Get("X-Tinfoil-Model") {
			case outsideModel:
				w.Header().Set("X-Tinfoil-Seal", replicaLabel)
				w.Header().Set("X-Tinfoil-Project", "tinfoilsh/"+outsideModel)
				io.WriteString(w, "{}")
			case failingModel:
				http.Error(w, "no healthy replicas", http.StatusServiceUnavailable)
			default:
				http.Error(w, "unknown model", http.StatusNotFound)
			}
		default:
			http.Error(w, "unexpected request", http.StatusTeapot)
		}
	}))
	t.Cleanup(g.Close)
	previous := http.DefaultTransport
	http.DefaultTransport = g.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	return g
}

// seen returns the requests that the gateway got for a path prefix.
func (g *fakeGateway) seen(method, prefix string) []*http.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	var matched []*http.Request
	for _, r := range g.requests {
		if r.Method == method && strings.HasPrefix(r.URL.Path, prefix) {
			matched = append(matched, r)
		}
	}
	return matched
}

func newTestAdapter(t *testing.T, g *fakeGateway) http.Handler {
	base, err := url.Parse(g.URL)
	if err != nil {
		t.Fatal(err)
	}
	root := make([]byte, 32)
	gw, err := newGateway(base, root)
	if err != nil {
		t.Fatal(err)
	}
	return newAdapter(gw.Transport, base, root)
}

func post(handler http.Handler, path, body string) *httptest.ResponseRecorder {
	return postAs(handler, "test-key", path, body)
}

func postAs(handler http.Handler, key, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, req)
	return answer
}

func errorMessage(t *testing.T, answer *httptest.ResponseRecorder) string {
	var body struct {
		Error struct{ Message, Type string }
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil {
		t.Fatalf("answer %q is not the adapter's error shape: %v", answer.Body, err)
	}
	return body.Error.Message
}

// recordingClient stands in for the gateway client: it keeps what the adapter
// hands it and answers 200.
type recordingClient struct {
	requests []*http.Request
	bodies   []string
}

func (c *recordingClient) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	c.requests, c.bodies = append(c.requests, r), append(c.bodies, string(body))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

// newRecordedAdapter returns an adapter with a root secret of its own that
// hands its requests to client.
func newRecordedAdapter(t *testing.T, client *recordingClient) (http.Handler, *url.URL) {
	base, err := url.Parse("https://gateway.example.com")
	if err != nil {
		t.Fatal(err)
	}
	root := make([]byte, 32)
	if _, err := rand.Read(root); err != nil {
		t.Fatal(err)
	}
	return newAdapter(client, base, root), base
}

func TestEachKeyGetsItsOwnCacheSecret(t *testing.T) {
	client := &recordingClient{}
	handler, _ := newRecordedAdapter(t, client)
	// secret is the cache secret in the body that the client got for a
	// request of key, with the request's other members as the caller sent them.
	secret := func(key, path, body string) string {
		if answer := postAs(handler, key, path, body); answer.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusOK, answer.Body)
		}
		var got, sent map[string]json.RawMessage
		if err := json.Unmarshal([]byte(client.bodies[len(client.bodies)-1]), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(body), &sent); err != nil {
			t.Fatal(err)
		}
		var value string
		if err := json.Unmarshal(got[userCacheSecretField], &value); err != nil || value == "" {
			t.Fatalf("client got cache secret %s for %s, want a non-empty string", got[userCacheSecretField], path)
		}
		delete(got, userCacheSecretField)
		delete(sent, userCacheSecretField)
		if !reflect.DeepEqual(got, sent) {
			t.Errorf("client got members %s, want the caller's %s", got, sent)
		}
		return value
	}

	const (
		thread      = `{"model":"` + servedModel + `","prompt_cache_key":"thread-1","messages":[]}`
		otherThread = `{"model":"` + servedModel + `","prompt_cache_key":"thread-2","messages":[]}`
		chosen      = "chosen-by-the-caller"
		withOwn     = `{"model":"` + servedModel + `","prompt_cache_key":"thread-1","user_cache_secret":"` + chosen + `","messages":[]}`
	)
	first := secret("key-1", "/v1/chat/completions", thread)
	for name, same := range map[string]string{
		"the same request again":         secret("key-1", "/v1/chat/completions", thread),
		"another prompt cache key":       secret("key-1", "/v1/chat/completions", otherThread),
		"a cache secret of the caller's": secret("key-1", "/v1/chat/completions", withOwn),
		"the responses path":             secret("key-1", "/v1/responses", thread),
		"the completions path":           secret("key-1", "/v1/completions", thread),
	} {
		if same != first {
			t.Errorf("%s: cache secret %q, want the key's %q", name, same, first)
		}
	}
	if first == chosen {
		t.Errorf("client got the caller's cache secret %q", chosen)
	}
	if other := secret("key-2", "/v1/chat/completions", thread); other == first {
		t.Errorf("two keys got the same cache secret %q", first)
	}
}

func TestPathWithoutACacheSecretIsUntouched(t *testing.T) {
	client := &recordingClient{}
	handler, base := newRecordedAdapter(t, client)

	const body = `{"model":"` + servedModel + `","user_cache_secret":"chosen-by-the-caller","input":"x"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("X-Tinfoil-Seal", replicaLabel)
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, req)
	if answer.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusOK, answer.Body)
	}
	if len(client.bodies) != 1 || client.bodies[0] != body {
		t.Fatalf("client got bodies %q, want the caller's %q", client.bodies, body)
	}
	sent := client.requests[0]
	if got := sent.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("client got Content-Type %q, want application/json", got)
	}
	if got := sent.Header.Get("X-Tinfoil-Seal"); got != "" {
		t.Errorf("client got the caller's X-Tinfoil-Seal %q, want none", got)
	}
	if got := sent.URL.Host; got != base.Host {
		t.Errorf("client got a request for %q, want the gateway %q", got, base.Host)
	}
}

// cachePrefix is the cache prefix that the gateway got with its latest
// request for a replica.
func (g *fakeGateway) cachePrefix(t *testing.T) string {
	picks := g.seen(http.MethodGet, "/replica-attestation")
	if len(picks) == 0 {
		t.Fatal("gateway was not asked for a replica")
	}
	return picks[len(picks)-1].Header.Get("X-Tinfoil-Cache-Prefix")
}

func TestCachePrefixIsBoundToTheKey(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)
	prefix := func(key, body string) string {
		postAs(handler, key, "/v1/chat/completions", body)
		return g.cachePrefix(t)
	}

	const (
		thread      = `{"model":"` + failingModel + `","prompt_cache_key":"thread-1","messages":[{"role":"user","content":"hello"}]}`
		otherThread = `{"model":"` + failingModel + `","prompt_cache_key":"thread-2","messages":[{"role":"user","content":"hello"}]}`
		withOwn     = `{"model":"` + failingModel + `","prompt_cache_key":"thread-1","user_cache_secret":"chosen-by-the-caller","messages":[{"role":"user","content":"hello"}]}`
	)
	first := prefix("key-1", thread)
	if first == "" {
		t.Fatal("gateway got no cache prefix for a request with a prompt cache key")
	}
	for name, same := range map[string]string{
		"the same request again":         prefix("key-1", thread),
		"a cache secret of the caller's": prefix("key-1", withOwn),
	} {
		if same != first {
			t.Errorf("%s: prefix %q, want the key's %q", name, same, first)
		}
	}
	for name, other := range map[string]string{
		"another key":              prefix("key-2", thread),
		"another prompt cache key": prefix("key-1", otherThread),
	} {
		if other == "" || other == first {
			t.Errorf("%s: prefix %q, want one that differs from %q", name, other, first)
		}
	}
}

func TestModelListComesFromTheGateway(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	for _, body := range []string{"", `{"model":"` + servedModel + `"}`} {
		req := httptest.NewRequest(http.MethodGet, modelsPath, strings.NewReader(body))
		req.Header.Set("X-Tinfoil-Model", servedModel)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, req)
		if answer.Code != http.StatusOK || answer.Body.String() != modelList {
			t.Fatalf("list with body %q: status %d, body %q, want the gateway's list", body, answer.Code, answer.Body)
		}
	}
	listed := g.seen(http.MethodGet, modelsPath)
	if len(listed) != 2 {
		t.Fatalf("gateway got %d model list requests, want 2", len(listed))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, r := range g.requests {
		if r.Header.Get("X-Tinfoil-Model") != "" || g.bodies[i] != "" {
			t.Errorf("gateway got header %q and body %q with the list request, want neither", r.Header.Get("X-Tinfoil-Model"), g.bodies[i])
		}
	}
}

func TestUnknownModelIsAnsweredWithTheServedModels(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	answer := post(handler, "/v1/chat/completions", `{"model":"`+unknownModel+`","messages":[]}`)
	if answer.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusNotFound, answer.Body)
	}
	message := errorMessage(t, answer)
	for _, want := range []string{unknownModel, servedModel, outsideModel, failingModel} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not name %q", message, want)
		}
	}
	if sent := g.seen(http.MethodPost, "/"); len(sent) != 0 {
		t.Errorf("gateway got %d requests for a model it does not serve, want none", len(sent))
	}
}

func TestModelOutsideTheInferenceRegistryIsRefused(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	answer := post(handler, "/v1/chat/completions", `{"model":"`+outsideModel+`","messages":[]}`)
	if answer.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusBadRequest, answer.Body)
	}
	if message := errorMessage(t, answer); !strings.Contains(message, outsideModel) {
		t.Errorf("message %q does not name the model", message)
	}
	if picks := g.seen(http.MethodGet, "/replica-attestation"); len(picks) == 0 {
		t.Error("gateway was not asked for a replica")
	}
	if sent := g.seen(http.MethodPost, "/"); len(sent) != 0 {
		t.Errorf("gateway got %d requests for a model outside the registry, want none", len(sent))
	}
}

func TestRepeatedModelMemberIsRefused(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	answer := post(handler, "/v1/embeddings", `{"model":"`+servedModel+`","model":"`+outsideModel+`","input":"x"}`)
	if answer.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusBadRequest, answer.Body)
	}
	if message := errorMessage(t, answer); !strings.Contains(message, "model") {
		t.Errorf("message %q does not name the repeated member", message)
	}
	if picks := g.seen(http.MethodGet, "/replica-attestation"); len(picks) != 0 {
		t.Errorf("gateway was asked for a replica %d times, want none", len(picks))
	}
}

func TestRefusedListRequestNamesNoUnknownModel(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	req := httptest.NewRequest(http.MethodGet, modelsPath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, req)
	if answer.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusBadRequest, answer.Body)
	}
	if message := errorMessage(t, answer); strings.Contains(message, "unknown model") {
		t.Errorf("message %q calls a list request an unknown model", message)
	}
}

func TestGatewayFailureIsNotTheCallersError(t *testing.T) {
	g := newFakeGateway(t)
	handler := newTestAdapter(t, g)

	answer := post(handler, "/v1/chat/completions", `{"model":"`+failingModel+`","messages":[]}`)
	if answer.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d: %s", answer.Code, http.StatusBadGateway, answer.Body)
	}
	if listed := g.seen(http.MethodGet, modelsPath); len(listed) != 0 {
		t.Errorf("gateway got %d model list requests after its own failure, want none", len(listed))
	}
}
