package docker

import (
	"orchestrator/internal/job"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestClampCPU(t *testing.T) {
	t.Parallel()
	cores := float64(runtime.NumCPU())

	// A request within the host's core count passes through unchanged.
	if got := clampCPU(0.5); got != 0.5 {
		t.Errorf("clampCPU(0.5) = %v, want 0.5", got)
	}
	if got := clampCPU(cores); got != cores {
		t.Errorf("clampCPU(%v) = %v, want %v", cores, got, cores)
	}
	// A request above the host's cores is clamped down so Docker won't reject it.
	if got := clampCPU(cores + 4); got != cores {
		t.Errorf("clampCPU(%v) = %v, want %v", cores+4, got, cores)
	}
}

// --- watchConfigFromRequest ---

func TestWatchConfigFromRequest_NoCallback(t *testing.T) {
	t.Parallel()
	req := &job.Request{ID: "job-1", Image: "alpine:latest"}
	h := dockerHandle{sidecarContainerID: "sc-1", jobContainerID: "jc-1"}

	cfg := watchConfigFromRequest(req, h)

	if cfg.jobID != "job-1" {
		t.Errorf("jobID: want job-1, got %s", cfg.jobID)
	}
	if cfg.image != "alpine:latest" {
		t.Errorf("image: want alpine:latest, got %s", cfg.image)
	}
	if cfg.sidecarID != "sc-1" {
		t.Errorf("sidecarID: want sc-1, got %s", cfg.sidecarID)
	}
	if cfg.workerID != "jc-1" {
		t.Errorf("workerID: want jc-1, got %s", cfg.workerID)
	}
	if cfg.dest != nil {
		t.Error("dest: want nil when no callback configured")
	}
}

func TestWatchConfigFromRequest_NilCallback(t *testing.T) {
	t.Parallel()
	req := &job.Request{ID: "job-1", Image: "alpine:latest", Callback: nil}

	cfg := watchConfigFromRequest(req, dockerHandle{})

	if cfg.dest != nil {
		t.Error("dest: want nil when Callback is nil")
	}
}

func TestWatchConfigFromRequest_EmptyCallbackURL(t *testing.T) {
	t.Parallel()
	req := &job.Request{
		ID:       "job-1",
		Image:    "alpine:latest",
		Callback: &job.Callback{URL: ""},
	}

	cfg := watchConfigFromRequest(req, dockerHandle{})

	if cfg.dest != nil {
		t.Error("dest: want nil when Callback.URL is empty")
	}
}

func TestWatchConfigFromRequest_FullCallback(t *testing.T) {
	t.Parallel()
	req := &job.Request{
		ID:    "job-1",
		Image: "alpine:latest",
		Meta:  map[string]string{"env": "prod"},
		Callback: &job.Callback{
			URL:    "https://example.com/cb",
			Key:    "secret",
			Events: []string{"orchestrator.job.start", "orchestrator.job.exit"},
		},
	}

	cfg := watchConfigFromRequest(req, dockerHandle{})

	if cfg.dest == nil {
		t.Fatal("dest: want non-nil")
	}
	if cfg.dest.URL != "https://example.com/cb" {
		t.Errorf("dest.URL: want https://example.com/cb, got %s", cfg.dest.URL)
	}
	if cfg.dest.Key != "secret" {
		t.Errorf("dest.Key: want secret, got %s", cfg.dest.Key)
	}
	if !reflect.DeepEqual(cfg.dest.Events, req.Callback.Events) {
		t.Errorf("dest.Events: want %v, got %v", req.Callback.Events, cfg.dest.Events)
	}
	if !reflect.DeepEqual(cfg.dest.Meta, req.Meta) {
		t.Errorf("dest.Meta: want %v, got %v", req.Meta, cfg.dest.Meta)
	}
}

// --- watchConfigFromState ---

func TestWatchConfigFromState_NoCallbackLabels(t *testing.T) {
	t.Parallel()
	cs := containerState{
		jobID:       "job-1",
		workerImage: "alpine:latest",
	}
	h := dockerHandle{sidecarContainerID: "sc-1", jobContainerID: "jc-1"}

	cfg := watchConfigFromState(cs, h)

	if cfg.jobID != "job-1" {
		t.Errorf("jobID: want job-1, got %s", cfg.jobID)
	}
	if cfg.image != "alpine:latest" {
		t.Errorf("image: want alpine:latest, got %s", cfg.image)
	}
	if cfg.sidecarID != "sc-1" {
		t.Errorf("sidecarID: want sc-1, got %s", cfg.sidecarID)
	}
	if cfg.workerID != "jc-1" {
		t.Errorf("workerID: want jc-1, got %s", cfg.workerID)
	}
	if cfg.dest != nil {
		t.Error("dest: want nil when no callback labels")
	}
}

func TestWatchConfigFromState_WithCallbackLabels(t *testing.T) {
	t.Parallel()
	cs := containerState{
		jobID:       "job-1",
		workerImage: "alpine:latest",
		workerLabels: map[string]string{
			"job.callback.url": "https://example.com/cb",
			"job.callback.key": "secret",
		},
	}

	cfg := watchConfigFromState(cs, dockerHandle{})

	if cfg.dest == nil {
		t.Fatal("dest: want non-nil")
	}
	if cfg.dest.URL != "https://example.com/cb" {
		t.Errorf("dest.URL: want https://example.com/cb, got %s", cfg.dest.URL)
	}
	if cfg.dest.Key != "secret" {
		t.Errorf("dest.Key: want secret, got %s", cfg.dest.Key)
	}
}

// --- callbackDestFromLabels ---

func TestCallbackDestFromLabels_NoURL(t *testing.T) {
	t.Parallel()
	for _, labels := range []map[string]string{nil, {}, {"job.callback.key": "k"}} {
		if dest := callbackDestFromLabels(labels); dest != nil {
			t.Errorf("want nil when no callback URL, got %+v", dest)
		}
	}
}

func TestCallbackDestFromLabels_URLOnly(t *testing.T) {
	t.Parallel()
	labels := map[string]string{"job.callback.url": "https://example.com/cb"}

	dest := callbackDestFromLabels(labels)

	if dest == nil {
		t.Fatal("want non-nil dest")
	}
	if dest.URL != "https://example.com/cb" {
		t.Errorf("URL: want https://example.com/cb, got %s", dest.URL)
	}
	if dest.Key != "" {
		t.Errorf("Key: want empty, got %s", dest.Key)
	}
	if dest.Events != nil {
		t.Errorf("Events: want nil, got %v", dest.Events)
	}
	if dest.Meta != nil {
		t.Errorf("Meta: want nil, got %v", dest.Meta)
	}
}

func TestCallbackDestFromLabels_WithKey(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url": "https://example.com/cb",
		"job.callback.key": "my-secret",
	}

	dest := callbackDestFromLabels(labels)

	if dest.Key != "my-secret" {
		t.Errorf("Key: want my-secret, got %s", dest.Key)
	}
}

func TestCallbackDestFromLabels_WithEvents(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url":    "https://example.com/cb",
		"job.callback.events": "orchestrator.job.start,orchestrator.job.exit",
	}

	dest := callbackDestFromLabels(labels)

	want := []string{"orchestrator.job.start", "orchestrator.job.exit"}
	if !reflect.DeepEqual(dest.Events, want) {
		t.Errorf("Events: want %v, got %v", want, dest.Events)
	}
}

func TestCallbackDestFromLabels_SingleEvent(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url":    "https://example.com/cb",
		"job.callback.events": "orchestrator.job.exit",
	}

	dest := callbackDestFromLabels(labels)

	want := []string{"orchestrator.job.exit"}
	if !reflect.DeepEqual(dest.Events, want) {
		t.Errorf("Events: want %v, got %v", want, dest.Events)
	}
}

func TestCallbackDestFromLabels_WithMeta(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url": "https://example.com/cb",
		"job.meta":         `{"env":"prod","region":"us-east-1"}`,
	}

	dest := callbackDestFromLabels(labels)

	want := map[string]string{"env": "prod", "region": "us-east-1"}
	if !reflect.DeepEqual(dest.Meta, want) {
		t.Errorf("Meta: want %v, got %v", want, dest.Meta)
	}
}

func TestCallbackDestFromLabels_InvalidMetaJSON(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url": "https://example.com/cb",
		"job.meta":         `not-valid-json`,
	}

	dest := callbackDestFromLabels(labels)

	// Invalid JSON should be silently ignored; dest is still returned
	if dest == nil {
		t.Fatal("want non-nil dest even with invalid meta JSON")
	}
	if dest.Meta != nil {
		t.Errorf("Meta: want nil on invalid JSON, got %v", dest.Meta)
	}
}

func TestCallbackDestFromLabels_AllFields(t *testing.T) {
	t.Parallel()
	labels := map[string]string{
		"job.callback.url":    "https://example.com/cb",
		"job.callback.key":    "secret",
		"job.callback.events": "orchestrator.job.start,orchestrator.job.log,orchestrator.job.exit",
		"job.meta":            `{"team":"platform"}`,
	}

	dest := callbackDestFromLabels(labels)

	if dest == nil {
		t.Fatal("want non-nil dest")
	}
	if dest.URL != "https://example.com/cb" {
		t.Error("URL mismatch")
	}
	if dest.Key != "secret" {
		t.Error("Key mismatch")
	}
	wantEvents := []string{"orchestrator.job.start", "orchestrator.job.log", "orchestrator.job.exit"}
	if !reflect.DeepEqual(dest.Events, wantEvents) {
		t.Errorf("Events: want %v, got %v", wantEvents, dest.Events)
	}
	wantMeta := map[string]string{"team": "platform"}
	if !reflect.DeepEqual(dest.Meta, wantMeta) {
		t.Errorf("Meta: want %v, got %v", wantMeta, dest.Meta)
	}
}

// The sidecar reports results; it holds no callback destination, signing key
// or meta.
func TestSidecarEnv_CarriesNoCallbackConfig(t *testing.T) {
	req := &job.Request{
		ID:        "job-1",
		Workspace: "/workspace",
		Callback:  &job.Callback{URL: "http://callbacks.test/hook", Key: "job-key", Events: []string{"orchestrator.job.artifact"}},
		Meta:      map[string]string{"projectId": "p1"},
	}
	env, err := sidecarEnv(req, "http://orchestrator:8080")
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "CALLBACK_") || strings.HasPrefix(kv, "JOB_META=") || strings.Contains(kv, "job-key") {
			t.Errorf("sidecar env carries %q", kv)
		}
	}
}

// The artifact sidecar touches files the worker left behind: it keeps only
// file access, unless the job mounts images, which needs a privileged sidecar.
func TestSidecarHostConfig_FileAccessOnly(t *testing.T) {
	req := &job.Request{ID: "job-1", Workspace: "/workspace"}

	hc := sidecarHostConfig(req, dockerHandle{volumeName: "job-job-1-workspace"}, nil)
	if hc.Privileged {
		t.Error("sidecar of a job without mounts must not be privileged")
	}
	if !slices.Contains(hc.CapDrop, "ALL") {
		t.Errorf("CapDrop = %v, want ALL", hc.CapDrop)
	}
	for _, c := range hc.CapAdd {
		if c != "CHOWN" && c != "DAC_OVERRIDE" && c != "FOWNER" {
			t.Errorf("CapAdd carries %s, want file access only", c)
		}
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges", hc.SecurityOpt)
	}
	if hc.PidsLimit == nil {
		t.Error("sidecar has no process cap")
	}

	if hc := sidecarHostConfig(req, dockerHandle{hostDir: "/tmp/job-1-ws"}, nil); !hc.Privileged {
		t.Error("sidecar of a mount job must be privileged to loop-mount")
	}
}

// A job's run is its sidecar container, so the config rebuilt from container
// state after a service restart names the same run as the one built when the
// job was submitted: a terminal event re-sent after the restart keeps its id.
// A resubmitted job id gets a new sidecar and so ids of its own.
func TestWatchConfigRunIsTheSidecar(t *testing.T) {
	sidecar := "4f2a9c1e7b3d5a6f8e0c2b4d6a8f0e1c3b5d7a9f1e3c5b7d9a0f2e4c6b8d0a1f"
	req := &job.Request{ID: "job-1", Image: "alpine:latest"}

	submitted := watchConfigFromRequest(req, dockerHandle{sidecarContainerID: sidecar})
	resumed := watchConfigFromState(containerState{jobID: "job-1"}, dockerHandle{sidecarContainerID: sidecar})
	rerun := watchConfigFromRequest(req, dockerHandle{sidecarContainerID: "9d8c7b6a5f4e" + sidecar[12:]})

	if submitted.run() != "4f2a9c1e7b3d" || resumed.run() != submitted.run() {
		t.Errorf("run = %q submitted, %q resumed, want both the short sidecar id 4f2a9c1e7b3d", submitted.run(), resumed.run())
	}
	if rerun.run() == submitted.run() {
		t.Errorf("a rerun with a new sidecar has the first run's id %q", rerun.run())
	}
	if got := (&watchConfig{sidecarID: "abc"}).run(); got != "abc" {
		t.Errorf("run of a short sidecar id = %q, want it whole", got)
	}
}

func TestWorkerLabels(t *testing.T) {
	t.Parallel()
	labels := workerLabels(&job.Request{
		ID:             "job-1",
		TimeoutSeconds: 60,
		Labels:         map[string]string{"project": "p1"},
		RequestID:      "req-42",
		Meta:           map[string]string{"tenant": "acme"},
		Callback:       &job.Callback{URL: "https://hooks.example.com/cb"},
	})
	want := map[string]string{
		"job.id":            "job-1",
		"job.type":          "worker",
		"managed-by":        "jobs-service",
		"job.timeout":       "60",
		"job.label.project": "p1",
		"job.request-id":    "req-42",
		"job.callback.url":  "https://hooks.example.com/cb",
		"job.meta":          `{"tenant":"acme"}`,
	}
	for k, v := range want {
		if labels[k] != v {
			t.Errorf("label %s: got %q, want %q", k, labels[k], v)
		}
	}
	if len(labels) != len(want) {
		t.Errorf("unexpected labels: %v", labels)
	}
}
