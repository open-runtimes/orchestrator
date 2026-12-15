package job

import (
	"orchestrator/internal/testutil"
	"strings"
	"testing"
	"time"
	"unicode"
)

// assertSentence checks the human half of a failure: something to show, cased
// as a sentence, and naming what it is about.
func assertSentence(t *testing.T, message, mentions string) {
	t.Helper()
	if message == "" || !unicode.IsUpper([]rune(message)[0]) || !strings.Contains(message, mentions) {
		t.Errorf("message = %q, want a sentence mentioning %q", message, mentions)
	}
}

// artifactEventData is the artifact callback as a subscriber sees it.
func artifactEventData(t *testing.T, r *ArtifactReport) map[string]any {
	t.Helper()

	r.JobID = "job-1"
	return testutil.WireData(t, ArtifactEvent(r, nil))
}

// failure reads the error object of a callback.
func failure(t *testing.T, data map[string]any) (code, message string) {
	t.Helper()
	f, ok := data["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error object in %v", data)
	}
	code, _ = f["code"].(string)
	message, _ = f["message"].(string)
	return code, message
}

// The artifact endpoint and the callback subscriber see the same report, so a
// field carried by one has to reach the other.
func TestBuildArtifactEventCarriesClassification(t *testing.T) {
	data := artifactEventData(t, &ArtifactReport{
		ID:          "code",
		Type:        "unarchive",
		Status:      "success",
		Format:      "squashfs",
		Compression: "lz4",
	})

	if data["format"] != "squashfs" {
		t.Errorf("format = %v, want squashfs", data["format"])
	}
	if data["compression"] != "lz4" {
		t.Errorf("compression = %v, want lz4", data["compression"])
	}
}

// Absent must stay distinguishable from a real value, so a subscriber can tell
// "could not be determined" from "genuinely uncompressed".
func TestBuildArtifactEventOmitsUnknownClassification(t *testing.T) {
	data := artifactEventData(t, &ArtifactReport{
		ID:     "code",
		Type:   "download",
		Status: "success",
	})

	for _, key := range []string{"format", "compression"} {
		if v, ok := data[key]; ok {
			t.Errorf("%s present as %v, want omitted", key, v)
		}
	}
}

// The code is the branchable half and the message the human half. An
// unrecognized reason is never promoted into a specific code, and never
// forwarded either: old sidecars wrote diagnostics meant for their own logs.
//
// The message's wording is free to change; what is pinned is that it names the
// thing that failed and never carries the legacy diagnostic.
func TestBuildArtifactEventReportsFailureCode(t *testing.T) {
	for _, tc := range []struct{ name, reason, message, code, mentions string }{
		{"coded sidecar", "archive_empty", "archive source.tar.gz is empty", "archive_empty", "source.tar.gz"},
		{"legacy sidecar", "failed to open /private/source?token=secret", "", "archive_extraction_failed", "extract"},
		{"future sidecar", "new_archive_code", "", "archive_extraction_failed", "extract"},
		{"missing reason", "", "", "archive_extraction_failed", "extract"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := artifactEventData(t, &ArtifactReport{
				ID: "extract", Type: "unarchive", Status: "failed",
				FailureReason: tc.reason, FailureMessage: tc.message,
			})
			code, message := failure(t, data)
			if code != tc.code || data["status"] != "failed" {
				t.Fatalf("unexpected failure callback: %v", data)
			}
			assertSentence(t, message, tc.mentions)
			if strings.Contains(message, "token=secret") {
				t.Errorf("legacy diagnostic reached the wire: %q", message)
			}
		})
	}
}

func TestBuildArtifactEventOmitsAbsentOptionalFields(t *testing.T) {
	data := artifactEventData(t, &ArtifactReport{ID: "code", Type: "download", Status: "success"})

	for _, key := range []string{"error", "content"} {
		if v, ok := data[key]; ok {
			t.Errorf("%s present as %v, want omitted", key, v)
		}
	}
	if data["artifactId"] != "code" {
		t.Errorf("artifactId = %v, want code", data["artifactId"])
	}
	if data["jobId"] != "job-1" {
		t.Errorf("jobId = %v, want job-1", data["jobId"])
	}
}

// The complete callback carries the job's working window, so a subscriber can
// bill input preparation and output upload along with the worker's own run.
func TestCompleteEventCarriesWorkingWindow(t *testing.T) {
	started := time.Date(2026, 12, 15, 7, 43, 27, 0, time.UTC)
	finished := started.Add(15 * time.Second)

	data := testutil.WireData(t, CompleteEvent("job-1", "", nil, started, finished))

	if data["startedAt"] != "2026-12-15T07:43:27Z" || data["finishedAt"] != "2026-12-15T07:43:42Z" {
		t.Errorf("window = %v → %v, want 07:43:27Z → 07:43:42Z", data["startedAt"], data["finishedAt"])
	}
	if data["durationSeconds"] != 15.0 {
		t.Errorf("durationSeconds = %v, want 15", data["durationSeconds"])
	}
}

// An unknown bound is left out rather than sent as the zero time, and with it
// the duration, so a subscriber never bills from 0001-01-01.
func TestCompleteEventOmitsUnknownWindow(t *testing.T) {
	finished := time.Date(2026, 12, 15, 7, 43, 42, 0, time.UTC)

	for name, tc := range map[string]struct{ started, finished time.Time }{
		"no window":           {},
		"no start":            {finished: finished},
		"finish before start": {started: finished, finished: finished.Add(-time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			data := testutil.WireData(t, CompleteEvent("job-1", "", nil, tc.started, tc.finished))
			if _, ok := data["durationSeconds"]; ok {
				t.Errorf("durationSeconds = %v, want it omitted", data["durationSeconds"])
			}
			if _, ok := data["startedAt"]; ok && tc.started.IsZero() {
				t.Errorf("startedAt = %v, want it omitted", data["startedAt"])
			}
		})
	}
}

// exit and complete happen once per run, so their ids are stable for a run: the
// same event sent twice (a takeover re-sending what the previous leader may
// have delivered) carries the same id, and a consumer can drop the repeat.
func TestTerminalEventIDsAreStablePerRun(t *testing.T) {
	if a, b := ExitEvent("job-1", "pod-a", nil, 0, "", "alpine", 1), ExitEvent("job-1", "pod-a", nil, 0, "", "alpine", 1); a.ID != b.ID || a.ID != "job-1-pod-a-exit" {
		t.Errorf("exit ids = %q, %q, want both job-1-pod-a-exit", a.ID, b.ID)
	}
	if a, b := CompleteEvent("job-1", "pod-a", nil, time.Time{}, time.Time{}), CompleteEvent("job-1", "pod-a", nil, time.Time{}, time.Time{}); a.ID != b.ID || a.ID != "job-1-pod-a-complete" {
		t.Errorf("complete ids = %q, %q, want both job-1-pod-a-complete", a.ID, b.ID)
	}
}

// A client may submit a job id again once the old Job is gone (Appwrite
// rebuilds a deployment under the same id). The rerun's exit must not carry
// the first run's id, or a consumer deduplicating on id drops it and the
// rerun never finishes.
func TestTerminalEventIDsDifferAcrossRunsOfAJobID(t *testing.T) {
	if ExitEvent("job-1", "pod-a", nil, 0, "", "alpine", 1).ID == ExitEvent("job-1", "pod-b", nil, 0, "", "alpine", 1).ID {
		t.Error("exit ids of two runs of job-1 collide")
	}
	if a, b := ExitEvent("job-1", "", nil, 0, "", "alpine", 1), ExitEvent("job-1", "", nil, 0, "", "alpine", 1); a.ID == b.ID {
		t.Errorf("exit id without a run = %q twice, want a per-send id rather than one shared by every run", a.ID)
	}
}
