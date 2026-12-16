package activator

import (
	"io"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/workload"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

// sandboxOpts is what a test needs to wire the sandbox proxy: the pod ports its
// fake backend listens on, and how long the broker may hold a request.
type sandboxOpts struct {
	proxyPort int32
	adminPort int32
	hold      time.Duration
}

const (
	testSandboxDomain = "sandboxes.example.test"
	testTokenLabel    = "sandbox.token"
	testToken         = "9f3c1a04b7e28d65f1024c8ba3e7d95f"
)

// newTestSandboxProxy wires the sandbox proxy over the Kubernetes target
// resolver, the way cmd/sandbox-proxy does.
func newTestSandboxProxy(t *testing.T, opts sandboxOpts, objs ...runtime.Object) *SandboxProxy {
	t.Helper()
	targets := NewPodTargets(fake.NewClientset(objs...), PodTargetsConfig{
		Namespace:  testRevisionNamespace,
		ManagedBy:  revisionManagedByValue,
		TokenLabel: testTokenLabel,
		ProxyPort:  opts.proxyPort,
		AdminPort:  opts.adminPort,
	})
	if err := targets.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return NewSandboxProxy(targets, SandboxConfig{Domain: testSandboxDomain, Hold: opts.hold}, nil)
}

func sandboxPod(token, name, ip string, ready bool) *corev1.Pod {
	pod := &corev1.Pod{
		Name:      name,
		Namespace: testRevisionNamespace,
		Labels: map[string]string{
			revisionLabelManagedBy: revisionManagedByValue,
			testTokenLabel:         token,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
	if ready {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	return pod
}

func sandboxRequest(t *testing.T, host string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+host+"/execute", nil)
	req.Host = host
	return req
}

// The Host's leading label IS the token — no lookup, no id→token indirection.
func TestSandboxEdge_ForwardsByHostToken(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/execute" {
			t.Errorf("backend saw path %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"exitCode":0}`)
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod(testToken, "sbx-1", ip, true))

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "s-"+testToken+"."+testSandboxDomain))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != `{"exitCode":0}` {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

// A guessed or stale token reaches nothing, and the wait is bounded by Hold —
// there is no scale-from-zero to wait for.
func TestSandboxEdge_UnknownToken503(t *testing.T) {
	act := newTestSandboxProxy(t, sandboxOpts{hold: 50 * time.Millisecond})

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "s-deadbeef."+testSandboxDomain))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestSandboxEdge_ForeignHost404(t *testing.T) {
	act := newTestSandboxProxy(t, sandboxOpts{hold: time.Second})

	for _, host := range []string{"app.example.com", "sandboxes.example.test", "s-abc.other.example"} {
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, sandboxRequest(t, host))
		if rec.Code != http.StatusNotFound {
			t.Errorf("host %q: status = %d, want 404", host, rec.Code)
		}
	}
}

// A sandbox still creating is reachable as soon as its sidecar answers, ahead
// of kubelet readiness propagation — that wait is most of a sub-second claim.
func TestSandboxEdge_CreatingPodReachedByDirectProbe(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, "served")
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: 2 * time.Second},
		sandboxPod(testToken, "sbx-1", ip, false)) // Running, not yet Ready

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "s-"+testToken+"."+testSandboxDomain))

	if rec.Code != http.StatusOK || rec.Body.String() != "served" {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

// On the Docker backend both data planes share one listener, so Matches decides
// which of them serves a request — and both domains default to the same value.
// A host that merely shares the sandbox domain has to fall through to the
// deployments plane instead of being read as a capability token.
func TestSandboxEdge_DeclinesANeighbouringHost(t *testing.T) {
	act := newTestSandboxProxy(t, sandboxOpts{hold: time.Second})

	for _, host := range []string{"myapp." + testSandboxDomain, "myapp.other.test"} {
		if act.Matches(host) {
			t.Errorf("%q matched — the deployments plane would never see it", host)
		}
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, sandboxRequest(t, host))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%q: status = %d, want 404", host, rec.Code)
		}
	}
	if !act.Matches("s-" + testToken + "." + testSandboxDomain) {
		t.Error("a sandbox host must still match")
	}
}

// Host matching is case-insensitive (DNS is), and a port on the Host header
// must not defeat it.
func TestSandboxEdge_HostNormalization(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod(testToken, "sbx-1", ip, true))

	for _, host := range []string{
		"s-" + testToken + "." + testSandboxDomain + ":8081",
		"s-" + testToken + ".SANDBOXES.EXAMPLE.TEST",
	} {
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, sandboxRequest(t, host))
		if rec.Code != http.StatusOK {
			t.Errorf("host %q: status = %d, want 200", host, rec.Code)
		}
	}
}

// Every path belongs to the sandbox. The proxy must not answer any of them
// itself — mounting its own /healthz on the data listener once shadowed the
// contract's /healthz for every sandbox behind it (its own probes live on the
// management listener instead).
func TestSandboxEdge_ClaimsNoPathOfItsOwn(t *testing.T) {
	var seen []string
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = io.WriteString(w, "sandbox")
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod(testToken, "sbx-1", ip, true))

	for _, path := range []string{"/healthz", "/execute", "/files/main.py", "/stats", "/ready", "/"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"http://s-"+testToken+"."+testSandboxDomain+path, nil)
		req.Host = "s-" + testToken + "." + testSandboxDomain
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "sandbox" {
			t.Errorf("%s: the proxy answered instead of the sandbox (status %d, body %q)", path, rec.Code, rec.Body.String())
		}
	}
	if len(seen) != 6 {
		t.Errorf("sandbox saw %v", seen)
	}
}

// A sandbox's extra ports are addressed by hostname, and the port rides in the
// same label as the token: one wildcard cert covers every port of every
// sandbox.
func TestSandboxEdge_PortLabelBecomesThePortHint(t *testing.T) {
	var hints []string
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hints = append(hints, r.Header.Get(workload.HeaderPort))
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod(testToken, "sbx-1", ip, true))

	for _, tc := range []struct{ host, want string }{
		{"s-" + testToken + "." + testSandboxDomain, ""},          // the pool's own port
		{"s-" + testToken + "-5173." + testSandboxDomain, "5173"}, // a declared extra
	} {
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, sandboxRequest(t, tc.host))
		if rec.Code != http.StatusOK {
			t.Fatalf("host %q: status = %d", tc.host, rec.Code)
		}
	}
	if len(hints) != 2 || hints[0] != "" || hints[1] != "5173" {
		t.Errorf("port hints reaching the sandbox: got %q", hints)
	}
}

// The hint is the hostname's to give. A client that sets the header itself must
// not reach a port its URL did not name.
func TestSandboxEdge_StripsClientSuppliedPortHint(t *testing.T) {
	var hints []string
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hints = append(hints, r.Header.Get(workload.HeaderPort))
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod(testToken, "sbx-1", ip, true))

	req := sandboxRequest(t, "s-"+testToken+"."+testSandboxDomain)
	req.Header.Set(workload.HeaderPort, "8001") // the sidecar's admin port
	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, req)

	if len(hints) != 1 || hints[0] != "" {
		t.Errorf("client-supplied hint survived: got %q", hints)
	}
}

// A token containing a hyphenated tail that is not a port must not be mistaken
// for one — the sandbox would be unreachable.
func TestSandboxEdge_NonNumericSuffixIsPartOfTheToken(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second},
		sandboxPod("abc-def", "sbx-1", ip, true))

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "s-abc-def."+testSandboxDomain))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

// A deleted sandbox must stop answering at its URL immediately, not when its pod
// finally goes. The token is the credential, so DELETE is the revocation — and a
// pod terminating for its grace period is still Running with a Ready sidecar,
// which the direct-probe path would happily route to.
func TestSandboxEdge_DeletedSandboxIsUnreachableWhileTerminating(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	pod := sandboxPod(testToken, "sbx-1", ip, true)
	now := metav1.Now()
	pod.DeletionTimestamp = &now

	act := newTestSandboxProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: 200 * time.Millisecond}, pod)

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "s-"+testToken+"."+testSandboxDomain))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a terminating sandbox must not serve: got %d, want 503", rec.Code)
	}
}

const testPreviewLabel = "sandbox.preview-token"

// newTestPreviewProxy wires the preview listener the way cmd/sandbox-proxy
// does: its own resolver, keyed on the preview token label.
func newTestPreviewProxy(t *testing.T, opts sandboxOpts, objs ...runtime.Object) *SandboxProxy {
	t.Helper()
	targets := NewPodTargets(fake.NewClientset(objs...), PodTargetsConfig{
		Namespace:  testRevisionNamespace,
		ManagedBy:  revisionManagedByValue,
		TokenLabel: testPreviewLabel,
		ProxyPort:  opts.proxyPort,
		AdminPort:  opts.adminPort,
	})
	if err := targets.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return NewSandboxProxy(targets, SandboxConfig{Domain: testSandboxDomain, Hold: opts.hold, Preview: true}, nil)
}

const testPreviewToken = "0b6d2e1f9a8c7d3e4f5a6b7c8d9e0f1a"

func previewPod(ip string) *corev1.Pod {
	pod := sandboxPod(testToken, "sbx-1", ip, true)
	pod.Labels[testPreviewLabel] = testPreviewToken
	return pod
}

// A preview host reaches the extra port it names, under the preview token,
// and is kept out of search indexes.
func TestSandboxPreview_ForwardsNamedPort(t *testing.T) {
	var hints []string
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hints = append(hints, r.Header.Get(workload.HeaderPort))
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestPreviewProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second}, previewPod(ip))

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, sandboxRequest(t, "p-"+testPreviewToken+"-5173."+testSandboxDomain))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(hints) != 1 || hints[0] != "5173" {
		t.Errorf("port hint: got %q", hints)
	}
	if got := rec.Header().Get("X-Robots-Tag"); got == "" {
		t.Error("preview responses must carry X-Robots-Tag")
	}
}

// The preview listener never reaches the agent: a host with no port (which
// would be the primary port) is refused, as is any agent-grammar host, and
// the agent token does not resolve as a preview token.
func TestSandboxPreview_NeverReachesTheAgent(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the sandbox must not be reached")
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestPreviewProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: 50 * time.Millisecond}, previewPod(ip))

	for _, host := range []string{
		"p-" + testPreviewToken + "." + testSandboxDomain, // no port: the primary
		"s-" + testToken + "." + testSandboxDomain,        // the agent host
		"s-" + testToken + "-5173." + testSandboxDomain,   // agent grammar, extra port
		"p-" + testToken + "-5173." + testSandboxDomain,   // the agent token as a preview token
	} {
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, sandboxRequest(t, host))
		if rec.Code == http.StatusOK {
			t.Errorf("host %q: got 200, want refused", host)
		}
	}
}

// newTestForwardedProxy wires the preview listener behind edge's ForwardAuth.
func newTestForwardedProxy(t *testing.T, opts sandboxOpts, objs ...runtime.Object) *SandboxProxy {
	t.Helper()
	act := newTestPreviewProxy(t, opts, objs...)
	act.cfg.Forwarded = true
	return act
}

func forwardedRequest(t *testing.T, token, port string) *http.Request {
	t.Helper()
	req := sandboxRequest(t, "4b1e9c07d2a35f86e0c1-"+port+".fra.appwrite.space")
	if token != "" {
		req.Header.Set(HeaderSandboxToken, token)
	}
	if port != "" {
		req.Header.Set(workload.HeaderPort, port)
	}
	return req
}

// Behind edge the Host is the exposed port's rule domain: the token and port
// come from the gateway's headers, and the token never reaches the sandbox.
func TestSandboxForwarded_RoutesByGatewayHeaders(t *testing.T) {
	var hints, tokens []string
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hints = append(hints, r.Header.Get(workload.HeaderPort))
		tokens = append(tokens, r.Header.Get(HeaderSandboxToken))
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestForwardedProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: time.Second}, previewPod(ip))

	rec := httptest.NewRecorder()
	act.ServeHTTP(rec, forwardedRequest(t, testPreviewToken, "5173"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(hints) != 1 || hints[0] != "5173" {
		t.Errorf("port hint: got %q", hints)
	}
	if len(tokens) != 1 || tokens[0] != "" {
		t.Errorf("the token must be dropped before the sandbox, got %q", tokens)
	}
	if got := rec.Header().Get("X-Robots-Tag"); got == "" {
		t.Error("preview responses must carry X-Robots-Tag")
	}
}

// Without the gateway's headers nothing is reachable, a preview host included:
// behind edge, only a port exposed through the API has a route at all.
func TestSandboxForwarded_RefusesWithoutGatewayHeaders(t *testing.T) {
	ip, port := revisionBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the sandbox must not be reached")
		w.WriteHeader(http.StatusOK)
	}))
	act := newTestForwardedProxy(t, sandboxOpts{proxyPort: port, adminPort: port, hold: 50 * time.Millisecond}, previewPod(ip))

	for name, req := range map[string]*http.Request{
		"preview host":      sandboxRequest(t, "p-"+testPreviewToken+"-5173."+testSandboxDomain),
		"no token":          forwardedRequest(t, "", "5173"),
		"no port":           forwardedRequest(t, testPreviewToken, ""),
		"malformed token":   forwardedRequest(t, "not-a-token", "5173"),
		"port out of range": forwardedRequest(t, testPreviewToken, "70000"),
		"agent token":       forwardedRequest(t, testToken, "5173"),
	} {
		rec := httptest.NewRecorder()
		act.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Errorf("%s: got 200, want refused", name)
		}
	}
}

// One Docker listener serves both grammars; the prefix picks the proxy.
func TestSandboxHosts_PrefixPicksTheProxy(t *testing.T) {
	agent := NewSandboxProxy(nil, SandboxConfig{Domain: testSandboxDomain}, nil)
	preview := NewSandboxProxy(nil, SandboxConfig{Domain: testSandboxDomain, Preview: true}, nil)
	hosts := SandboxHosts{Agent: agent, Preview: preview}

	if !preview.Claims("p-"+testPreviewToken+"-5173."+testSandboxDomain) || agent.Claims("p-"+testPreviewToken+"-5173."+testSandboxDomain) {
		t.Error("a preview host belongs to the preview proxy only")
	}
	if preview.Claims("p-" + testPreviewToken + "." + testSandboxDomain) {
		t.Error("an unported preview host must not be claimed")
	}
	if !hosts.Claims("s-"+testToken+"."+testSandboxDomain) || !hosts.Claims("p-"+testPreviewToken+"-3000."+testSandboxDomain) {
		t.Error("the listener must claim both grammars")
	}
	if (SandboxHosts{Agent: agent}).Claims("p-" + testPreviewToken + "-5173." + testSandboxDomain) {
		t.Error("with previews off, preview hosts are not claimed")
	}
}
