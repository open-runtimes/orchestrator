package warm

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"orchestrator/internal/artifact"
	"orchestrator/internal/config"
	"orchestrator/internal/deployment"
	"orchestrator/internal/kube"
	"orchestrator/internal/pool"
	"orchestrator/internal/workload"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	VolumeWorkspace = "workspace"
	VolumeTmp       = "tmp"
	// VolumeShim holds the shim's FIFO and log, apart from the workspace: a
	// mounting pod's workspace is the node agent's, which gVisor does not share
	// between containers, so a FIFO there never connects the sidecar and shim.
	VolumeShim    = "pool-shim"
	workspacePath = config.DefaultWorkspace
	shimDirPath   = "/var/run/pool-shim"
	shimName      = ".pool/shim"
	shimPath      = workspacePath + "/" + shimName

	portNameProxy          = "proxy"
	portNameAdmin          = "admin"
	annotationPoolSpecHash = "warm.orchestrator.open-runtimes.io/pool-spec-hash"

	// envSharedVolume is where the sidecar and shim expect the workspace.
	envSharedVolume = config.EnvSharedVolume
)

// RandHex returns n random bytes hex-encoded (2n characters, RFC-1123 safe).
func RandHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// PoolLabels are stamped on every warm pod, and are the selector consumers
// reuse for their own objects.
func (m *Manager) PoolLabels(poolID string) map[string]string {
	return map[string]string{
		LabelManagedBy:    m.cfg.Naming.ManagedBy,
		m.cfg.Naming.Pool: poolID,
	}
}

// PoolAnnotations are what a warm pod of a declared pool is built with: the
// hash of the spec it came from, without which it is never claimed.
func (m *Manager) PoolAnnotations(poolID string) map[string]string {
	annotations := map[string]string{}
	if p := m.byID[poolID]; p != nil {
		annotations[annotationPoolSpecHash] = poolSpecHash(&p.Spec, m.cfg)
	}
	return annotations
}

// buildPod maps a pod shape onto one warm pod, named {prefix}-{id}-{suffix} (the
// name is chosen by the caller — the claim token derives from it). All
// containers share an emptyDir workspace:
//
//   - initContainer "shim-install": copies the pool-shim binary into the
//     workspace (the pool image is the user's runtime and has no shim), exits;
//   - initContainer "agent-install" (when the consumer declares an Agent): the
//     publishing image, its command replaced by a copy of the binary into the
//     workspace — how a sandbox pool serves the contract from any image;
//   - initContainer "proxy": the workload-sidecar as a native sidecar
//     (restartPolicy: Always) in pool mode — armed with the claim token, its
//     /ready probe is the warm-ready gate before a claim and the serving
//     gate after;
//   - container "workload": the pool image with its entrypoint overridden to
//     the shim, which idles on a FIFO until the sidecar signals the exec.
//
// RestartPolicy Never: when the exec'd workload exits, the pod completes and
// the kubelet SIGTERMs the sidecar — the pod is discarded, never reused.
func (m *Manager) buildPod(p *pool.Spec, poolID, name, token string) *corev1.Pod {
	autoMount := false
	podVolumes, _ := kube.PersistentVolumes(p.Volumes)
	cfg := m.cfg
	workspaceVolume := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	var mounting *kube.Mounting
	if p.Mounts {
		mounting = new(kube.NewMounting(cfg.MountAgentPort, rand.Text()))
		workspaceVolume = mounting.Workspace
	}
	warmPod := &corev1.Pod{
		Name: name, Labels: m.PoolLabels(poolID),
		Annotations: map[string]string{annotationPoolSpecHash: poolSpecHash(p, cfg)},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: gracePeriod(p),
			AutomountServiceAccountToken:  &autoMount,
			// The namespace's services are no business of a workload, and
			// their addresses would show in its environment.
			EnableServiceLinks: new(false),
			Tolerations:        cfg.Tolerations,
			NodeSelector:       cfg.NodeSelector,
			Affinity:           cfg.Pin.Affinity(p.PlacementKey),
			SecurityContext:    kube.PodSecurity(cfg.PodSecurityContext),
			Volumes: append([]corev1.Volume{
				{Name: VolumeWorkspace, VolumeSource: workspaceVolume},
				{Name: VolumeTmp, EmptyDir: &corev1.EmptyDirVolumeSource{}},
				{Name: VolumeShim, EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}, podVolumes...),
			InitContainers: initContainers(cfg, token, mounting),
			Containers:     []corev1.Container{workloadContainer(p, cfg)},
		},
	}
	// Isolation tier (docs/operations.md): a POOL dimension — warm pods are
	// runtime-fixed at creation, so warm pools are keyed by (image,
	// runtimeClass). gvisor/kata stamp their mapped RuntimeClass; runc (the
	// default) stamps nothing.
	if rc := kube.RuntimeClassFor(cfg.RuntimeClasses, p.RuntimeClass); rc != "" {
		warmPod.Spec.RuntimeClassName = &rc
	}
	if p.RuntimeClass == deployment.RuntimeClassGvisor && mounting == nil {
		maps.Copy(warmPod.Annotations, gvisorWorkspaceHints())
	}
	if p.RuntimeClass == deployment.RuntimeClassGvisor {
		maps.Copy(warmPod.Annotations, gvisorShareHints(VolumeShim))
	}
	return warmPod
}

// gvisorWorkspaceHints makes the workspace one mount shared by every container
// in a gVisor pod. Without them runsc mounts the emptyDir into each container
// on its own, and the FIFO the shim creates there is an in-sentry pipe only the
// workload container can reach: the sidecar's write end never finds a reader
// and every claim fails at shimOpenTimeout. The runsc shim resolves the
// volume's source from its name and serves an emptyDir hinted this way as a
// pod-wide tmpfs, so the workspace counts against the pod's memory.
// A mounting pool keeps its own propagating volume and gets no hint.
func gvisorWorkspaceHints() map[string]string { return gvisorShareHints(VolumeWorkspace) }

// gvisorShareHints shares an emptyDir between the pod's containers under
// gVisor, as one tmpfs, so a FIFO in it connects them.
func gvisorShareHints(volume string) map[string]string {
	return map[string]string{
		"dev.gvisor.spec.mount." + volume + ".share": "pod",
		"dev.gvisor.spec.mount." + volume + ".type":  "tmpfs",
	}
}

// poolSpecHash identifies what a warm pod was built from, so a pool whose spec
// changes is replaced. Turning the node mount agent on or off changes a
// mounting pool's pods too, and so does a change to the operator's pod security
// context, to the endpoint its proxy redeems S3 grants at, or to the agent
// image reaches warm pods only by replacing them, and so does a gVisor pod's
// shared workspace.
func poolSpecHash(spec *pool.Spec, cfg Config) string {
	encoded, _ := json.Marshal(spec)
	if spec.Mounts && cfg.MountAgentPort > 0 {
		encoded = append(encoded, " agent"...)
	}
	// gVisor pods built before the workspace hints cannot be claimed: their
	// sidecar never reaches the shim's FIFO, so they must be replaced.
	if spec.RuntimeClass == deployment.RuntimeClassGvisor && !spec.Mounts {
		encoded = append(encoded, " gvisor-workspace"...)
	}
	// A pod built before the shim had its own volume waits on the FIFO elsewhere.
	encoded = append(encoded, " shim-volume"...)
	// The consumer's environment is part of the pod: a pod built before it
	// changed lacks it and must be replaced.
	if cfg.WorkloadEnv != nil {
		env, _ := json.Marshal(cfg.WorkloadEnv(spec))
		encoded = append(encoded, env...)
	}
	// So is where the workload finds the volume.
	if volume := workloadVolume(spec, cfg); volume != workspacePath {
		encoded = append(encoded, " volume:"+volume...)
	}
	if custom := workloadSecurity(spec, cfg); custom != nil {
		security, _ := json.Marshal(custom)
		encoded = append(encoded, security...)
	}
	// A gVisor pod built before its init containers declared limits has no
	// pod-level memory limit, the only one gVisor enforces. Under runc each
	// container's own limit applies, so those pods are kept.
	if spec.RuntimeClass == deployment.RuntimeClassGvisor {
		encoded = append(encoded, " install-limits"...)
	}
	// A pod built before CPU was capped would keep bursting, and one built
	// under another burst would keep its old cap.
	if cfg.CPULimit {
		encoded = append(encoded, " cpu-limit"...)
		if burst := cpuBurst(cfg); burst != 1 {
			encoded = append(encoded, " cpu-burst "+strconv.FormatFloat(burst, 'g', -1, 64)...)
		}
	}
	if cfg.PresignEndpoint != "" {
		encoded = append(encoded, " "+cfg.PresignEndpoint...)
	}
	// The agent is copied in when the pod is built: a pod built before the
	// agent image changed would serve the old agent to every claim.
	if cfg.Agent.Image != "" {
		encoded = append(encoded, " agent-image "+cfg.Agent.Image...)
	}
	// A pod built with service links shows every service in the namespace,
	// and the API server, to the workload: it must be replaced, not claimed.
	encoded = append(encoded, " no-service-links"...)
	if security, _ := json.Marshal(cfg.PodSecurityContext); string(security) != "{}" {
		encoded = append(encoded, security...)
	}
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("sha256:%x", sum[:])
}

// initContainers builds the pod's init containers in order: the shim install,
// the optional agent install, then the sidecar (a native sidecar, which the
// kubelet starts and leaves running).
func initContainers(cfg Config, token string, mounting *kube.Mounting) []corev1.Container {
	containers := []corev1.Container{shimInstallContainer(cfg)}
	if cfg.Agent.Image != "" {
		containers = append(containers, agentInstallContainer(cfg))
	}
	return append(containers, proxyContainer(cfg, token, mounting))
}

// agentInstallContainer copies the contract-serving binary out of the image that
// publishes it. Plain `cp` with no shell and no mkdir, so the only thing the
// publishing image must provide is the binary and a cp — and the pinned tag or
// digest of that image IS the version pin.
func agentInstallContainer(cfg Config) corev1.Container {
	return corev1.Container{
		Name:            ContainerAgentInstall,
		Image:           cfg.Agent.Image,
		ImagePullPolicy: corev1.PullPolicy(cfg.WorkerImagePullPolicy),
		Command:         []string{"cp", cfg.Agent.Source, cfg.Agent.Dest},
		Resources:       kube.InstallResources(),
		VolumeMounts:    []corev1.VolumeMount{{Name: VolumeWorkspace, MountPath: workspacePath}},
		SecurityContext: kube.HardenedSecurityContext(cfg.RunAsUser),
	}
}

// shimInstallContainer copies the shim binary into the shared workspace
// before anything else runs. Plain init container: runs to completion first.
func shimInstallContainer(cfg Config) corev1.Container {
	return corev1.Container{
		Name:            ContainerShimInstall,
		Image:           cfg.ShimImage,
		ImagePullPolicy: corev1.PullPolicy(cfg.SidecarImagePullPolicy),
		Args:            []string{"-install", shimPath},
		Resources:       kube.InstallResources(),
		VolumeMounts:    []corev1.VolumeMount{{Name: VolumeWorkspace, MountPath: workspacePath}},
		SecurityContext: kube.HardenedSecurityContext(cfg.RunAsUser),
	}
}

// proxyContainer is the workload-sidecar in pool mode: a native sidecar
// listening from pod start, holding the claim endpoints. Its kubelet /ready
// probe gates the pod's Ready condition — warm-ready while unclaimed. It is
// hardened unless the shape lets a claim mount.
func proxyContainer(cfg Config, token string, mounting *kube.Mounting) corev1.Container {
	alwaysRestart := corev1.ContainerRestartPolicyAlways
	env := []corev1.EnvVar{
		{Name: workload.EnvClaimToken, Value: token},
		{Name: envSharedVolume, Value: workspacePath},
		{Name: workload.EnvTargetHost, Value: "127.0.0.1"},
	}
	workspace := corev1.VolumeMount{Name: VolumeWorkspace, MountPath: workspacePath}
	security := kube.HardenedSecurityContext(cfg.RunAsUser)
	if mounting != nil {
		env = append(env, corev1.EnvVar{Name: workload.EnvMounts, Value: "true"})
		env = append(env, mounting.SidecarEnv...)
		workspace.MountPropagation = &mounting.SidecarPropagation
		security = mounting.SidecarSecurity
	}
	// The proxy materializes s3:// artifacts in-process on claim. A claim
	// carries grants for them, never keys; this is where they are redeemed.
	if cfg.PresignEndpoint != "" {
		env = append(env, corev1.EnvVar{Name: artifact.EnvPresignEndpoint, Value: cfg.PresignEndpoint})
	}
	env = append(env, shimEnv())
	return corev1.Container{
		Name:            ContainerProxy,
		Image:           cfg.SidecarImage,
		ImagePullPolicy: corev1.PullPolicy(cfg.SidecarImagePullPolicy),
		Env:             env,
		Ports: []corev1.ContainerPort{
			{Name: portNameProxy, ContainerPort: workload.DefaultProxyPort},
			{Name: portNameAdmin, ContainerPort: workload.DefaultAdminPort},
		},
		ReadinessProbe: &corev1.Probe{
			HTTPGet: &corev1.HTTPGetAction{
				Path: "/ready",
				Port: intstr.FromInt32(workload.DefaultAdminPort),
			},
			PeriodSeconds:    1,
			FailureThreshold: 3,
		},
		RestartPolicy:   &alwaysRestart,
		Resources:       sidecarResources(cfg),
		VolumeMounts:    []corev1.VolumeMount{workspace, shimMount()},
		SecurityContext: security,
	}
}

// sidecarResources is the proxy's resources. When the workload's CPU is capped
// the proxy is capped as well: the pod's cgroup gets a CPU limit only when
// every container declares one, and under gVisor that is the limit enforced.
func sidecarResources(cfg Config) corev1.ResourceRequirements {
	resources := kube.SidecarResources()
	if cfg.CPULimit {
		resources.Limits[corev1.ResourceCPU] = resource.MustParse(kube.SidecarCPULimit)
	}
	return resources
}

// gracePeriod is how long teardown may take: the drain, the post-phase
// artifacts, and the unmount all happen inside it. Nil leaves Kubernetes' own
// default, which is fine for a claim with nothing to do on the way out.
func gracePeriod(p *pool.Spec) *int64 {
	if p.TerminationGracePeriodSeconds <= 0 {
		return nil
	}
	grace := int64(p.TerminationGracePeriodSeconds)
	return &grace
}

// workerWorkspaceMount receives mounts only for a shape that lets a claim
// make them.
func workerWorkspaceMount(p *pool.Spec, volume string) corev1.VolumeMount {
	m := corev1.VolumeMount{Name: VolumeWorkspace, MountPath: volume}
	if p.Mounts {
		m.MountPropagation = ptr.To(corev1.MountPropagationHostToContainer)
	}
	return m
}

// workloadContainer is the shape's image, entrypoint overridden to the installed
// shim so the container idles until a claim execs the real payload.
func workloadContainer(p *pool.Spec, cfg Config) corev1.Container {
	// The consumer's settings come first so the pool can override them: an
	// operator who sets SANDBOX_PORT explicitly means it.
	declared := map[string]string{}
	if cfg.WorkloadEnv != nil {
		maps.Copy(declared, cfg.WorkloadEnv(p))
	}
	maps.Copy(declared, p.Environment)

	env := make([]corev1.EnvVar, 0, len(declared))
	for _, k := range slices.Sorted(maps.Keys(declared)) {
		env = append(env, corev1.EnvVar{Name: k, Value: declared[k]})
	}

	// A workload that keeps its image's user runs as root while the sidecar
	// does not, so the shim must hand the sidecar its FIFO.
	security := kube.HardenedSecurityContext(cfg.RunAsUser)
	if custom := workloadSecurity(p, cfg); custom != nil {
		security = custom
		env = append(env, corev1.EnvVar{Name: workload.EnvShimFIFOOwner, Value: strconv.FormatInt(cfg.RunAsUser, 10)})
	}

	// The shim finds its FIFO where the volume is, which it is told only when
	// that is not the workspace.
	volume := workloadVolume(p, cfg)
	if volume != workspacePath {
		env = append(env, corev1.EnvVar{Name: envSharedVolume, Value: volume})
	}
	env = append(env, shimEnv())

	_, workerVolumeMounts := kube.PersistentVolumes(p.Volumes)
	return corev1.Container{
		Name:            ContainerWorkload,
		Image:           p.Image,
		ImagePullPolicy: corev1.PullPolicy(cfg.WorkerImagePullPolicy),
		Command:         []string{volume + "/" + shimName},
		Env:             env,
		WorkingDir:      volume,
		VolumeMounts: append([]corev1.VolumeMount{
			workerWorkspaceMount(p, volume),
			{Name: VolumeTmp, MountPath: "/tmp"},
			shimMount(),
		}, workerVolumeMounts...),
		Resources:       workloadResources(p, cfg),
		SecurityContext: security,
	}
}

// shimEnv and shimMount give the sidecar and the workload the shim's volume.
func shimEnv() corev1.EnvVar { return corev1.EnvVar{Name: config.EnvShimDir, Value: shimDirPath} }

func shimMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: VolumeShim, MountPath: shimDirPath}
}

// workloadVolume is where the workload container mounts the workspace volume.
func workloadVolume(p *pool.Spec, cfg Config) string {
	if cfg.WorkloadVolume != nil {
		if v := cfg.WorkloadVolume(p); v != "" {
			return v
		}
	}
	return workspacePath
}

// workloadResources is the workload container's resources: the overcommitted
// request, plus a cpu limit at the declared cores times the burst when the
// consumer caps CPU.
func workloadResources(p *pool.Spec, cfg Config) corev1.ResourceRequirements {
	resources := cfg.Overcommit.WorkerResources(p.CPU, p.Memory)
	if cfg.CPULimit && p.CPU > 0 {
		if resources.Limits == nil {
			resources.Limits = corev1.ResourceList{}
		}
		resources.Limits[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(math.Ceil(p.CPU*cpuBurst(cfg)*1000)), resource.DecimalSI)
	}
	return resources
}

// cpuBurst is the multiplier on the declared cores, never below 1.
func cpuBurst(cfg Config) float64 {
	return max(cfg.CPUBurst, 1)
}

// workloadSecurity is the consumer's security context for the workload
// container, or nil to keep the hardened one.
func workloadSecurity(p *pool.Spec, cfg Config) *corev1.SecurityContext {
	if cfg.WorkloadSecurity == nil {
		return nil
	}
	return cfg.WorkloadSecurity(p)
}
