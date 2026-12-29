package kubernetes

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"orchestrator/internal/artifact"
	"orchestrator/internal/config"
	"orchestrator/internal/job"
	"orchestrator/internal/kube"
	"orchestrator/internal/workload"
	"regexp"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	LabelManagedBy = "managed-by"
	LabelJobID     = "job.id"
	ManagedByValue = "jobs-service"

	AnnotationCallbackURL    = "job.callback.url"
	AnnotationCallbackKey    = "job.callback.key"
	AnnotationCallbackEvents = "job.callback.events"
	AnnotationMeta           = "job.meta"

	ContainerArtifactPre = "artifact-pre"
	ContainerWorker      = "worker"
	ContainerSidecar     = "sidecar"
	VolumeWorkspace      = "workspace"
)

// watchConfig holds the per-job values a watcher needs to emit callbacks.
// Namespace and K8s Job name are fixed / derivable (single namespace per
// orchestrator; job name is jobNameFor(jobID)) so they're not carried here.
type watchConfig struct {
	jobID string
	// run is the UID of the pod running the job: unlike the job id, which a
	// client may reuse once the old Job is gone, no two runs share it.
	run   string
	image string
	dest  *job.CallbackDest
}

func callbackDestFromAnnotations(ann map[string]string) *job.CallbackDest {
	url := ann[AnnotationCallbackURL]
	if url == "" {
		return nil
	}
	var meta map[string]string
	if raw := ann[AnnotationMeta]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			slog.Warn("Ignoring undecodable meta annotation", "error", err)
		}
	}
	var events []string
	if raw := ann[AnnotationCallbackEvents]; raw != "" {
		events = strings.Split(raw, ",")
	}
	return &job.CallbackDest{
		Meta:   meta,
		URL:    url,
		Key:    ann[AnnotationCallbackKey],
		Events: events,
	}
}

func hasSyncedMount(artifacts []artifact.Artifact) bool {
	for _, a := range artifacts {
		if m, ok := a.(*artifact.Mount); ok && m.Sync != "" {
			return true
		}
	}
	return false
}

// maxJobNameLength is the longest label value, because Kubernetes copies a job's
// name into the job-name label on its pods.
const maxJobNameLength = 63

var invalidJobNameChars = regexp.MustCompile(`[^a-z0-9.-]`)

// jobNameFor returns a valid Kubernetes job name for jobID. An ID that is already
// valid keeps its plain name. Anything else, such as one holding capital letters
// or too long for the job-name label Kubernetes adds to its pods, is normalised
// and made unique with a hash of the original ID.
func jobNameFor(jobID string) string {
	name := "job-" + jobID
	normalised := invalidJobNameChars.ReplaceAllString(strings.ToLower(name), "-")
	if normalised == name && len(name) <= maxJobNameLength {
		return name
	}

	hash := sha256.Sum256([]byte(jobID))
	suffix := "-" + hex.EncodeToString(hash[:4])
	if limit := maxJobNameLength - len(suffix); len(normalised) > limit {
		normalised = normalised[:limit]
	}

	return strings.TrimRight(normalised, "-.") + suffix
}

// buildJob maps a job.Request to a batch/v1.Job.
//
// Preparation runs once in a regular init container. The native sidecar holds
// mounts and processes outputs on SIGTERM after the worker exits.
func buildJob(req *job.Request, cfg Config, sidecarImage string) *batchv1.Job {
	workspace := req.Workspace
	if workspace == "" {
		workspace = config.DefaultWorkspace
	}

	hasMounts := artifact.HasMount(req.Artifacts)
	// One Job, one pod: its workspace token is minted here.
	mounting := kube.NewMounting(cfg.MountAgentPort, rand.Text())
	workspaceVolume := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	var agentEnv []corev1.EnvVar
	if hasMounts {
		workspaceVolume, agentEnv = mounting.Workspace, mounting.SidecarEnv
	}

	labels := req.ResourceLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[LabelManagedBy] = ManagedByValue
	labels[LabelJobID] = req.ID
	annotations := jobAnnotations(req)

	ttl := int32(cfg.JobRetention.Seconds())
	backoffLimit := int32(0)
	parallelism := int32(1)
	completions := int32(1)
	grace := cfg.TerminationGracePeriodSeconds

	alwaysRestart := corev1.ContainerRestartPolicyAlways

	// Base workspace mount, shared by all containers. When the job mounts an
	// image, either the resident sidecar establishes the mount and propagates it
	// outward (Bidirectional, which requires a privileged container), or, in
	// agent mode, the node mount agent establishes it from the host; the worker
	// receives it either way (HostToContainer). A startup probe gates the worker
	// until mounts are ready. Preparation completes in the preceding init container.
	sidecarMounts := []corev1.VolumeMount{{Name: VolumeWorkspace, MountPath: workspace}}
	workerMounts := []corev1.VolumeMount{{Name: VolumeWorkspace, MountPath: workspace}}

	// Persistent volumes attach to the worker only — the sidecars operate on the
	// workspace, not the user's storage.
	pvVolumes, pvMounts := kube.PersistentVolumes(req.Volumes)
	workerMounts = append(workerMounts, pvMounts...)

	var sidecarSecurityContext *corev1.SecurityContext
	// Bound execution and resident sidecar mount retries.
	deadline := int64(req.TimeoutSeconds)
	if deadline <= 0 {
		deadline = 1800 // same default as job.Service
	}
	var startupProbe *corev1.Probe
	if hasMounts {
		startupProbe = &corev1.Probe{
			Exec:             &corev1.ExecAction{Command: []string{"/ko-app/job-sidecar", "-check-mounts"}},
			PeriodSeconds:    1,
			FailureThreshold: int32(deadline),
		}
		hostToContainer := corev1.MountPropagationHostToContainer
		workerMounts[0].MountPropagation = &hostToContainer
		sidecarMounts[0].MountPropagation = &mounting.SidecarPropagation
		sidecarSecurityContext = mounting.SidecarSecurity
	} else if _, postJob := artifact.Partition(req.Artifacts); len(postJob) > 0 {
		// Post-job artifacts read worker output and write where preparation did,
		// whatever the owner or mode of either.
		sidecarSecurityContext = kube.FileAccessSecurityContext()
	}

	// A user namespace of its own (Config.HostUsers), except where it cannot
	// work: Kubernetes refuses one to a pod with a privileged container (a
	// sidecar that mounts without the agent), the agent refuses a synced
	// mount in one, and a persistent volume's filesystem may not support the
	// ID-mapped mounts it needs (NFS does not).
	privileged := hasMounts && cfg.MountAgentPort == 0
	var hostUsers *bool
	if !cfg.HostUsers && !privileged && !hasSyncedMount(req.Artifacts) && len(req.Volumes) == 0 {
		hostUsers = new(false)
	}

	var cmd []string
	if req.Command != "" {
		cmd = []string{"/bin/sh", "-c", req.Command}
	}

	sidecarPull := corev1.PullPolicy(cfg.SidecarImagePullPolicy)
	workerPull := corev1.PullPolicy(cfg.WorkerImagePullPolicy)

	// Neither the sidecar nor the worker needs the K8s API; without a mounted
	// SA token the worker also can't read the pod's annotations (callback key).
	automount := false

	podSpec := corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		ServiceAccountName:            cfg.ServiceAccount,
		AutomountServiceAccountToken:  &automount,
		HostUsers:                     hostUsers,
		Tolerations:                   cfg.Tolerations,
		NodeSelector:                  cfg.NodeSelector,
		SecurityContext:               kube.PodSecurity(cfg.PodSecurityContext),
		TerminationGracePeriodSeconds: &grace,
		Volumes: append([]corev1.Volume{
			{Name: VolumeWorkspace, VolumeSource: workspaceVolume},
		}, pvVolumes...),
		InitContainers: []corev1.Container{
			{
				Name:            ContainerArtifactPre,
				Image:           sidecarImage,
				ImagePullPolicy: sidecarPull,
				Args:            []string{"-mode=pre"},
				Env:             sidecarEnv(req, cfg.ArtifactEndpoint, workspace),
				VolumeMounts:    []corev1.VolumeMount{{Name: VolumeWorkspace, MountPath: workspace}},
			},
			{
				Name:            ContainerSidecar,
				Image:           sidecarImage,
				ImagePullPolicy: sidecarPull,
				Args:            []string{"-mode=post"},
				Env:             append(sidecarEnv(req, cfg.ArtifactEndpoint, workspace), agentEnv...),
				VolumeMounts:    sidecarMounts,
				RestartPolicy:   &alwaysRestart,
				SecurityContext: sidecarSecurityContext,
				StartupProbe:    startupProbe,
			},
		},
		Containers: []corev1.Container{
			{
				Name:            ContainerWorker,
				Image:           req.Image,
				ImagePullPolicy: workerPull,
				Command:         cmd,
				Env:             workerEnv(req),
				WorkingDir:      workspace,
				VolumeMounts:    workerMounts,
				Resources:       cfg.Overcommit.WorkerResources(req.CPU, req.Memory),
				SecurityContext: kube.WorkloadSecurityContext(),
			},
		},
	}

	for _, s := range cfg.ImagePullSecrets {
		podSpec.ImagePullSecrets = append(podSpec.ImagePullSecrets, corev1.LocalObjectReference{Name: s})
	}

	return &batchv1.Job{
		Name:        jobNameFor(req.ID),
		Labels:      labels,
		Annotations: annotations,
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds:   &deadline,
			Parallelism:             &parallelism,
			Completions:             &completions,
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: annotations,
				},
				Spec: podSpec,
			},
		},
	}
}

func jobAnnotations(req *job.Request) map[string]string {
	annotations := map[string]string{}
	if req.Callback != nil && req.Callback.URL != "" {
		annotations[AnnotationCallbackURL] = req.Callback.URL
		if req.Callback.Key != "" {
			annotations[AnnotationCallbackKey] = req.Callback.Key
		}
		if len(req.Callback.Events) > 0 {
			annotations[AnnotationCallbackEvents] = strings.Join(req.Callback.Events, ",")
		}
	}
	if len(req.Meta) > 0 {
		if metaJSON, err := json.Marshal(req.Meta); err == nil {
			annotations[AnnotationMeta] = string(metaJSON)
		}
	}
	if req.RequestID != "" {
		annotations[job.LabelRequestID] = req.RequestID
	}
	return annotations
}

func workerEnv(req *job.Request) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(req.Environment))
	for k, v := range req.Environment {
		out = append(out, corev1.EnvVar{Name: k, Value: v})
	}
	return out
}

func sidecarEnv(req *job.Request, artifactEndpoint, workspace string) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "JOB_ID", Value: req.ID},
		{Name: config.EnvSharedVolume, Value: workspace},
		{Name: "TIMEOUT_SECONDS", Value: strconv.Itoa(req.TimeoutSeconds)},
	}
	// MarshalArtifacts injects each artifact's "type" field, which the sidecar
	// needs to unmarshal them back into concrete types.
	if artifactsJSON, err := artifact.MarshalArtifacts(req.Artifacts); err == nil {
		env = append(env, corev1.EnvVar{Name: workload.EnvArtifacts, Value: string(artifactsJSON)})
	}
	if artifactEndpoint != "" {
		env = append(env, corev1.EnvVar{Name: "ARTIFACT_ENDPOINT", Value: artifactEndpoint})
	}
	if req.ArtifactToken != "" {
		env = append(env, corev1.EnvVar{Name: "ARTIFACT_TOKEN", Value: req.ArtifactToken})
	}
	// Grants, never keys: the sidecar redeems them at the jobs service, where it also reports.
	if grants := artifact.GrantsFor(req.Artifacts, config.LoadS3Profiles()).JSON(); grants != "" {
		env = append(env, corev1.EnvVar{Name: artifact.EnvS3Grants, Value: grants})
		env = append(env, corev1.EnvVar{Name: artifact.EnvPresignEndpoint, Value: artifactEndpoint})
	}
	// No callback URL, key or meta: the service delivers the sidecar's reports
	// to the destination recorded on the Job, so the sidecar never holds the
	// signing key.
	return env
}
