package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"orchestrator/internal/artifact"
	"orchestrator/internal/config"
	"orchestrator/internal/job"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"
)

// clampCPU limits a CPU request to the host's core count. Docker rejects a
// NanoCPUs value above the number of cores on the daemon, so a request larger
// than the build host (e.g. 8 CPUs on a 4-core host) would otherwise fail
// container creation outright.
func clampCPU(cpu float64) float64 {
	if maxCPU := float64(runtime.NumCPU()); cpu > maxCPU {
		return maxCPU
	}
	return cpu
}

// watchConfig holds everything needed to watch a job's lifecycle.
// Built from either a job.Request (normal path) or containerState (resume path).
type watchConfig struct {
	jobID     string
	image     string
	sidecarID string
	workerID  string
	timeout   time.Duration // worker deadline; 0 for none
	dest      *job.CallbackDest
}

// run identifies this run of the job by its sidecar container, which lives
// from input preparation to the end of post-job artifacts. Short form, as the
// Docker CLI prints it.
func (c *watchConfig) run() string {
	return c.sidecarID[:min(12, len(c.sidecarID))]
}

// containerState is the Docker state needed to reconstruct a watchConfig on resume.
// Collected once via inspectContainers, then mapped purely in memory.
type containerState struct {
	jobID           string
	workerExitCode  int               // exit code of the worker container
	workerOOMKilled bool              // worker was killed by the kernel OOM killer
	workerImage     string            // e.g. "alpine:latest"
	workerLabels    map[string]string // worker container labels (callback config, meta)
}

// inspectContainers reads the Docker state needed for resume mapping.
func inspectContainers(ctx context.Context, cli *client.Client, jobID, workerID string) (containerState, error) {
	cs := containerState{jobID: jobID}
	if workerID == "" {
		return cs, nil
	}
	infoResult, err := cli.ContainerInspect(ctx, workerID, client.ContainerInspectOptions{})

	info := infoResult.Container
	if err != nil {
		return cs, err
	}
	cs.workerExitCode = info.State.ExitCode
	cs.workerOOMKilled = info.State.OOMKilled
	cs.workerImage = info.Config.Image
	cs.workerLabels = info.Config.Labels
	return cs, nil
}

// watchConfigFromRequest maps a job.Request and dockerHandle to a watchConfig.
func watchConfigFromRequest(req *job.Request, h dockerHandle) *watchConfig {
	cfg := &watchConfig{
		jobID:     req.ID,
		image:     req.Image,
		sidecarID: h.sidecarContainerID,
		workerID:  h.jobContainerID,
		timeout:   time.Duration(req.TimeoutSeconds) * time.Second,
	}
	if req.Callback != nil && req.Callback.URL != "" {
		cfg.dest = &job.CallbackDest{
			Meta:   req.Meta,
			URL:    req.Callback.URL,
			Key:    req.Callback.Key,
			Events: req.Callback.Events,
		}
	}
	return cfg
}

// watchConfigFromState maps inspected Docker container state and a dockerHandle to a watchConfig.
// This is a pure function — no API calls.
func watchConfigFromState(cs containerState, h dockerHandle) *watchConfig {
	return &watchConfig{
		jobID:     cs.jobID,
		image:     cs.workerImage,
		sidecarID: h.sidecarContainerID,
		workerID:  h.jobContainerID,
		timeout:   timeoutFromLabels(cs.workerLabels),
		dest:      callbackDestFromLabels(cs.workerLabels),
	}
}

// timeoutFromLabels reads the worker deadline recorded at creation. Workers
// created before it was recorded carry none; their sidecar still bounds them.
func timeoutFromLabels(labels map[string]string) time.Duration {
	seconds, err := strconv.Atoi(labels["job.timeout"])
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// callbackDestFromLabels parses callback destination from worker container labels.
// Callback config is stored as labels at creation time so it survives service restarts.
func callbackDestFromLabels(labels map[string]string) *job.CallbackDest {
	callbackURL := labels["job.callback.url"]
	if callbackURL == "" {
		return nil
	}

	var meta map[string]string
	if raw := labels["job.meta"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			slog.Warn("Ignoring undecodable job.meta label", "error", err)
		}
	}

	var events []string
	if raw := labels["job.callback.events"]; raw != "" {
		events = strings.Split(raw, ",")
	}

	return &job.CallbackDest{
		Meta:   meta,
		URL:    callbackURL,
		Key:    labels["job.callback.key"],
		Events: events,
	}
}

// workerLabels are the worker container's labels: identity, the deadline,
// the caller's labels and request ID, and the original callback config, so
// the callback can be reconstructed on resume without reading the sidecar's
// proxy-rewritten env vars.
func workerLabels(req *job.Request) map[string]string {
	labels := req.ResourceLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["job.id"] = req.ID
	labels["job.type"] = "worker"
	labels["managed-by"] = "jobs-service"
	labels["job.timeout"] = strconv.Itoa(req.TimeoutSeconds) // the deadline survives a restart
	if req.RequestID != "" {
		labels[job.LabelRequestID] = req.RequestID
	}

	if req.Callback != nil && req.Callback.URL != "" {
		labels["job.callback.url"] = req.Callback.URL
		if req.Callback.Key != "" {
			labels["job.callback.key"] = req.Callback.Key
		}
		if len(req.Callback.Events) > 0 {
			labels["job.callback.events"] = strings.Join(req.Callback.Events, ",")
		}
	}
	if len(req.Meta) > 0 {
		if metaJSON, err := json.Marshal(req.Meta); err == nil {
			labels["job.meta"] = string(metaJSON)
		}
	}
	return labels
}

// sidecarEnv is the job sidecar's environment. It carries what the sidecar
// needs to run the artifacts and report on them, and nothing about where those
// reports end up: the callback URL, its signing key and the job's meta stay
// with the service, which looks them up when a report arrives.
func sidecarEnv(req *job.Request, artifactEndpoint string) ([]string, error) {
	env := []string{
		"JOB_ID=" + req.ID,
		fmt.Sprintf("TIMEOUT_SECONDS=%d", req.TimeoutSeconds),
		config.EnvSharedVolume + "=" + req.Workspace,
	}

	// MarshalArtifacts injects each artifact's "type" field, which the sidecar
	// needs to unmarshal them back into concrete types.
	artifactsJSON, err := artifact.MarshalArtifacts(req.Artifacts)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal artifacts: %w", err)
	}
	env = append(env, "ARTIFACTS_JSON="+string(artifactsJSON))

	if artifactEndpoint != "" {
		env = append(env, "ARTIFACT_ENDPOINT="+artifactEndpoint)
	}
	if req.ArtifactToken != "" {
		env = append(env, "ARTIFACT_TOKEN="+req.ArtifactToken)
	}

	// Grants, never keys: the sidecar redeems them at the orchestrator.
	if grants := artifact.GrantsFor(req.Artifacts, config.LoadS3Profiles()).JSON(); grants != "" {
		env = append(env, artifact.EnvS3Grants+"="+grants, artifact.EnvPresignEndpoint+"="+artifactEndpoint)
	}
	return env, nil
}
