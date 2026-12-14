package warm

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"orchestrator/internal/config"
	"orchestrator/internal/mountagent"
	"orchestrator/internal/pool"
	"orchestrator/internal/workload"
	"reflect"
	"slices"
	"strings"
	"testing"

	"orchestrator/internal/deployment"
	"orchestrator/internal/kube"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// mapperPool is testPool plus the resource and env fields buildPod maps.
func mapperPool() *pool.Spec {
	p := testPool("std").Spec
	p.CPU = 0.5
	p.Memory = 256
	p.Environment = map[string]string{"B": "2", "A": "1"}
	return &p
}

// testBuilder is a Manager wired for pod-shape assertions only.
func testBuilder(t *testing.T, tune ...func(*Config)) *Manager {
	t.Helper()
	cfg := Config{SidecarImage: "sidecar:latest", ShimImage: "shim:latest", RunAsUser: 65532, Naming: testNaming}
	for _, f := range tune {
		f(&cfg)
	}
	return New(fake.NewClientset(), nil, cfg)
}

func TestBuildPod_Shape(t *testing.T) {
	t.Parallel()
	pod := testBuilder(t).buildPod(mapperPool(), "std", "pool-std-aabbc", "aabbccdd")

	if pod.Name != "pool-std-aabbc" {
		t.Errorf("want the caller-chosen name (the claim token derives from it), got %q", pod.Name)
	}
	if pod.Labels[LabelManagedBy] != testNaming.ManagedBy || pod.Labels[testNaming.Pool] != "std" {
		t.Errorf("labels: got %v", pod.Labels)
	}
	if pod.Labels[testNaming.Claim] != "" {
		t.Error("a warm pod must not carry a claim label")
	}
	if pod.Annotations[annotationPoolSpecHash] != poolSpecHash(mapperPool(), Config{}) {
		t.Errorf("warm pod must identify its fixed pool spec without storing a token: got %v", pod.Annotations)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restart policy: want Never, got %s", pod.Spec.RestartPolicy)
	}
	if pod.Spec.EnableServiceLinks == nil || *pod.Spec.EnableServiceLinks {
		t.Error("service links must be off, or the namespace's services show in the workload's environment")
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("service account token must not be mounted")
	}
	if len(pod.Spec.Volumes) != 3 {
		t.Fatalf("want workspace + tmp + shim volumes, got %v", pod.Spec.Volumes)
	}

	if len(pod.Spec.InitContainers) != 2 {
		t.Fatalf("want 2 init containers, got %d", len(pod.Spec.InitContainers))
	}
	install := pod.Spec.InitContainers[0]
	if install.Name != ContainerShimInstall || install.Image != "shim:latest" {
		t.Errorf("shim-install: got %s/%s", install.Name, install.Image)
	}
	if len(install.Args) != 2 || install.Args[0] != "-install" || install.Args[1] != shimPath {
		t.Errorf("shim-install args: got %v", install.Args)
	}
	if install.RestartPolicy != nil {
		t.Error("shim-install must be a plain init container (run to completion)")
	}

	sidecar := pod.Spec.InitContainers[1]
	if sidecar.Name != ContainerProxy || sidecar.Image != "sidecar:latest" {
		t.Errorf("proxy: got %s/%s", sidecar.Name, sidecar.Image)
	}
	if sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Error("proxy must be a native sidecar (restartPolicy Always)")
	}
	env := map[string]string{}
	for _, e := range sidecar.Env {
		env[e.Name] = e.Value
	}
	if env[workload.EnvClaimToken] != "aabbccdd" || env[envSharedVolume] != workspacePath || env[workload.EnvTargetHost] != "127.0.0.1" {
		t.Errorf("proxy env: got %v", env)
	}
	if len(sidecar.Ports) != 2 || sidecar.Ports[0].ContainerPort != workload.DefaultProxyPort || sidecar.Ports[1].ContainerPort != workload.DefaultAdminPort {
		t.Errorf("proxy ports: got %v", sidecar.Ports)
	}
	probe := sidecar.ReadinessProbe
	if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != "/ready" || probe.HTTPGet.Port.IntValue() != int(workload.DefaultAdminPort) {
		t.Errorf("proxy readiness probe (the warm-ready gate): got %+v", probe)
	}

	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("want 1 container, got %d", len(pod.Spec.Containers))
	}
	worker := pod.Spec.Containers[0]
	if worker.Name != ContainerWorkload || worker.Image != "runtime:latest" {
		t.Errorf("workload: got %s/%s", worker.Name, worker.Image)
	}
	if len(worker.Command) != 1 || worker.Command[0] != shimPath {
		t.Errorf("workload command must be the shim, got %v", worker.Command)
	}
	if worker.WorkingDir != workspacePath {
		t.Errorf("workload workdir: got %q", worker.WorkingDir)
	}
	if len(worker.Env) != 3 || worker.Env[0].Name != "A" || worker.Env[1].Name != "B" || worker.Env[2].Name != config.EnvShimDir {
		t.Errorf("workload env (sorted): got %v", worker.Env)
	}
	if len(worker.VolumeMounts) != 3 {
		t.Errorf("workload mounts (workspace + tmp + shim): got %v", worker.VolumeMounts)
	}
}

func TestBuildPod_Tolerations(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) {
		c.Tolerations = []corev1.Toleration{{Key: "workload", Value: "edge-builds", Effect: corev1.TaintEffectNoSchedule}}
	})
	got := builder.buildPod(mapperPool(), "std", "pool-std-x", "tok").Spec.Tolerations
	if len(got) != 1 || got[0].Key != "workload" {
		t.Errorf("tolerations: want workload=edge-builds:NoSchedule, got %+v", got)
	}
}

func TestBuildPod_Resources(t *testing.T) {
	t.Parallel()
	pod := testBuilder(t).buildPod(mapperPool(), "std", "pool-std-x", "tok")
	res := pod.Spec.Containers[0].Resources

	if got := res.Requests.Cpu().MilliValue(); got != 500 {
		t.Errorf("cpu request: want 500m, got %dm", got)
	}
	if _, capped := res.Limits[corev1.ResourceCPU]; capped {
		t.Error("workload must have NO cpu limit (CFS-throttling)")
	}
	memRequest, memLimit := res.Requests[corev1.ResourceMemory], res.Limits[corev1.ResourceMemory]
	if memRequest.Value() != 256<<20 || memLimit.Value() != 256<<20 {
		t.Errorf("memory request=limit: want 256Mi/256Mi, got %s/%s", memRequest.String(), memLimit.String())
	}

	// A bare pool keeps no workload resources at all.
	bare := testBuilder(t).buildPod(&pool.Spec{Image: "img"}, "bare", "pool-bare-x", "tok")
	bareRes := bare.Spec.Containers[0].Resources
	if len(bareRes.Requests) != 0 || len(bareRes.Limits) != 0 {
		t.Errorf("bare pool resources: got %+v", bareRes)
	}
}

func TestBuildPod_SecurityFloor(t *testing.T) {
	t.Parallel()
	pod := testBuilder(t).buildPod(mapperPool(), "std", "pool-std-x", "tok")
	containers := append(pod.Spec.InitContainers, pod.Spec.Containers...)
	for _, c := range containers {
		sc := c.SecurityContext
		if sc == nil {
			t.Fatalf("%s: no security context", c.Name)
		}
		if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.RunAsUser == nil || *sc.RunAsUser != 65532 {
			t.Errorf("%s: want non-root 65532, got %+v", c.Name, sc)
		}
		if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			t.Errorf("%s: privilege escalation must be off", c.Name)
		}
		if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
			t.Errorf("%s: want all capabilities dropped", c.Name)
		}
		if sc.SeccompProfile != nil || pod.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Errorf("%s: want RuntimeDefault seccomp from the pod", c.Name)
		}
		if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
			t.Errorf("%s: want read-only rootfs", c.Name)
		}
	}
}

func TestBuildPod_RuntimeClass(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) {
		c.RuntimeClasses, _ = kube.ParseRuntimeClasses("kata=kata-qemu")
	})

	for tier, want := range map[string]string{
		"":                            "",
		deployment.RuntimeClassRunc:   "",
		deployment.RuntimeClassGvisor: "gvisor",
		deployment.RuntimeClassKata:   "kata-qemu",
	} {
		p := mapperPool()
		p.RuntimeClass = tier
		got := builder.buildPod(p, "std", "pool-std-1", "token").Spec.RuntimeClassName
		switch {
		case want == "" && got != nil:
			t.Errorf("tier %q: want no runtimeClassName, got %q", tier, *got)
		case want != "" && (got == nil || *got != want):
			t.Errorf("tier %q: want runtimeClassName %q, got %v", tier, want, got)
		}
	}
}

// A gVisor pod shares its workspace as one mount across containers, or the
// shim's FIFO is unreachable from the sidecar; other tiers get no hint.
func TestBuildPod_GvisorWorkspaceHints(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t)
	share := "dev.gvisor.spec.mount." + VolumeWorkspace + ".share"
	kind := "dev.gvisor.spec.mount." + VolumeWorkspace + ".type"

	for tier, want := range map[string]bool{
		"":                            false,
		deployment.RuntimeClassRunc:   false,
		deployment.RuntimeClassGvisor: true,
		deployment.RuntimeClassKata:   false,
	} {
		p := mapperPool()
		p.RuntimeClass = tier
		annotations := builder.buildPod(p, "std", "pool-std-1", "token").Annotations
		if want {
			if annotations[share] != "pod" || annotations[kind] != "tmpfs" {
				t.Errorf("tier %q: want workspace share=pod type=tmpfs, got share=%q type=%q", tier, annotations[share], annotations[kind])
			}
			continue
		}
		if _, ok := annotations[share]; ok {
			t.Errorf("tier %q: want no gVisor mount hint, got %v", tier, annotations)
		}
	}
}

// The shim and the sidecar meet on an emptyDir of their own, shared at pod
// level under gVisor: a mounting pod's workspace is the node agent's, which
// gVisor does not share between containers.
func TestBuildPod_ShimVolume(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) { c.MountAgentPort = 9878 })
	share := "dev.gvisor.spec.mount." + VolumeShim + ".share"

	for _, tc := range []struct {
		tier   string
		mounts bool
	}{
		{deployment.RuntimeClassGvisor, true},
		{deployment.RuntimeClassGvisor, false},
		{deployment.RuntimeClassRunc, true},
	} {
		p := mapperPool()
		p.RuntimeClass, p.Mounts = tc.tier, tc.mounts
		pod := builder.buildPod(p, "std", "pool-std-1", "token")

		if !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == VolumeShim && v.EmptyDir != nil
		}) {
			t.Errorf("tier %q mounts %v: no shim emptyDir in %v", tc.tier, tc.mounts, pod.Spec.Volumes)
		}
		if shared := pod.Annotations[share] == "pod"; shared != (tc.tier == deployment.RuntimeClassGvisor) {
			t.Errorf("tier %q mounts %v: shim volume shared %v, annotations %v", tc.tier, tc.mounts, shared, pod.Annotations)
		}
		proxy := pod.Spec.InitContainers[len(pod.Spec.InitContainers)-1]
		for _, c := range []corev1.Container{proxy, pod.Spec.Containers[0]} {
			mounted := slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.Name == VolumeShim && m.MountPath == shimDirPath
			})
			told := slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool {
				return e.Name == config.EnvShimDir && e.Value == shimDirPath
			})
			if !mounted || !told {
				t.Errorf("tier %q mounts %v, container %s: shim dir mounted %v env %v", tc.tier, tc.mounts, c.Name, mounted, told)
			}
		}
	}
}

// gVisor pods built before the workspace hints are unclaimable, so the hint
// changes a gVisor pool's spec hash and its stale pods are replaced.
func TestPoolSpecHash_GvisorWorkspace(t *testing.T) {
	t.Parallel()
	p := mapperPool()
	p.RuntimeClass = deployment.RuntimeClassGvisor
	encoded, _ := json.Marshal(p)
	sum := sha256.Sum256(encoded)
	if poolSpecHash(p, Config{}) == fmt.Sprintf("sha256:%x", sum[:]) {
		t.Error("gVisor pool hash must cover the workspace hints, got the bare spec hash")
	}
}

// A warm pod carries the consumer's environment, so a change to it must replace
// the pods built before.
func TestPoolSpecHash_WorkloadEnv(t *testing.T) {
	t.Parallel()
	p := mapperPool()
	env := func(v string) Config {
		return Config{WorkloadEnv: func(*pool.Spec) map[string]string { return map[string]string{"HOME": v} }}
	}
	if poolSpecHash(p, env("/tmp")) == poolSpecHash(p, Config{}) {
		t.Error("the hash must cover the workload environment")
	}
	if poolSpecHash(p, env("/tmp")) == poolSpecHash(p, env("/home")) {
		t.Error("a changed workload environment must change the hash")
	}
}

// A consumer that caps CPU gets a cpu limit at the declared cores; otherwise
// the workload keeps a request only and bursts into idle cores.
func TestBuildPod_CPULimit(t *testing.T) {
	t.Parallel()
	capped := containerNamed(t, testBuilder(t, func(c *Config) { c.CPULimit = true }).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if got := capped.Resources.Limits.Cpu().MilliValue(); got != 500 {
		t.Errorf("cpu limit: want 500m, got %dm", got)
	}
	if got := capped.Resources.Limits.Memory().Value(); got != 256*1024*1024 {
		t.Errorf("memory limit: want 256Mi kept, got %d", got)
	}

	bursting := containerNamed(t, testBuilder(t).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if _, ok := bursting.Resources.Limits[corev1.ResourceCPU]; ok {
		t.Errorf("without CPULimit the workload has no cpu limit, got %v", bursting.Resources.Limits)
	}

	if poolSpecHash(mapperPool(), Config{CPULimit: true}) == poolSpecHash(mapperPool(), Config{}) {
		t.Error("the hash must cover the cpu cap, or warm pods built before it keep bursting")
	}
}

// A burst multiplies the declared cores into the cap, and warm pods built
// under another burst are rebuilt.
func TestBuildPod_CPUBurst(t *testing.T) {
	t.Parallel()
	doubled := containerNamed(t, testBuilder(t, func(c *Config) { c.CPULimit = true; c.CPUBurst = 2 }).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if got := doubled.Resources.Limits.Cpu().MilliValue(); got != 1000 {
		t.Errorf("cpu limit: want 1000m, got %dm", got)
	}
	if poolSpecHash(mapperPool(), Config{CPULimit: true, CPUBurst: 2}) == poolSpecHash(mapperPool(), Config{CPULimit: true}) {
		t.Error("the hash must cover the burst, or warm pods built under the old cap keep it")
	}
	if poolSpecHash(mapperPool(), Config{CPULimit: true, CPUBurst: 1}) != poolSpecHash(mapperPool(), Config{CPULimit: true}) {
		t.Error("a burst of 1 is the plain cap and must not rebuild warm pods")
	}
}

// The kubelet sets the pod's cgroup limit for a resource only when every
// container declares one, init containers included. Under gVisor that pod
// cgroup is the only limit on the sandbox, so each container must declare both
// once CPU is capped.
func TestBuildPod_EveryContainerDeclaresLimits(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) {
		c.CPULimit = true
		c.Agent = Agent{Image: "agent:latest", Source: "/agent", Dest: "/workspace/.pool/agent"}
	})
	pod := builder.buildPod(mapperPool(), "std", "pool-std-aabbc", "tok")
	for _, c := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
		if c.Resources.Limits.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
			t.Errorf("container %s: want cpu and memory limits, got %v", c.Name, c.Resources.Limits)
		}
	}
}

// A consumer can let the workload keep its image's user. The shim then runs as
// root while the sidecar does not, so it is told whom to hand its FIFO to.
func TestBuildPod_WorkloadSecurity(t *testing.T) {
	t.Parallel()
	custom := kube.WorkloadSecurityContext()
	builder := testBuilder(t, func(c *Config) {
		c.WorkloadSecurity = func(*pool.Spec) *corev1.SecurityContext { return custom }
	})
	worker := containerNamed(t, builder.buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if !reflect.DeepEqual(worker.SecurityContext, kube.WorkloadSecurityContext()) {
		t.Errorf("workload security: want the consumer's, got %+v", worker.SecurityContext)
	}
	if !slices.Contains(worker.Env, corev1.EnvVar{Name: workload.EnvShimFIFOOwner, Value: "65532"}) {
		t.Errorf("want %s=65532 in %v", workload.EnvShimFIFOOwner, worker.Env)
	}

	hardened := containerNamed(t, testBuilder(t).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if hardened.SecurityContext.ReadOnlyRootFilesystem == nil || !*hardened.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("without a consumer context the workload stays hardened")
	}
	for _, e := range hardened.Env {
		if e.Name == workload.EnvShimFIFOOwner {
			t.Errorf("a hardened workload shares the sidecar's uid and needs no %s", e.Name)
		}
	}
}

// A consumer that declares an Agent gets an extra init container that copies the
// binary out of the image publishing it — how a sandbox pool serves the contract
// from an image that implements nothing.
func TestBuildPod_AgentInstall(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) {
		c.Agent = Agent{
			Image:  "ghcr.io/open-runtimes/sandbox:0.3.0",
			Source: "/usr/local/bin/sandbox",
			Dest:   "/workspace/.sandbox-agent",
		}
	})
	pod := builder.buildPod(mapperPool(), "std", "sbx-py-aabbc", "tok")

	if len(pod.Spec.InitContainers) != 3 {
		t.Fatalf("want shim-install, agent-install, proxy; got %d", len(pod.Spec.InitContainers))
	}
	agent := pod.Spec.InitContainers[1]
	if agent.Name != ContainerAgentInstall || agent.Image != "ghcr.io/open-runtimes/sandbox:0.3.0" {
		t.Errorf("agent-install: got %s/%s", agent.Name, agent.Image)
	}
	// Plain cp: no shell, no mkdir, so the publishing image needs to contain
	// nothing but the binary and a cp.
	if got := agent.Command; len(got) != 3 || got[0] != "cp" || got[1] != "/usr/local/bin/sandbox" || got[2] != "/workspace/.sandbox-agent" {
		t.Errorf("agent-install command: got %v", got)
	}
	if agent.RestartPolicy != nil {
		t.Error("agent-install must be a plain init container (run to completion)")
	}
	if len(agent.VolumeMounts) != 1 || agent.VolumeMounts[0].MountPath != workspacePath {
		t.Errorf("agent-install must mount the workspace: got %v", agent.VolumeMounts)
	}
	if agent.SecurityContext == nil || agent.SecurityContext.RunAsNonRoot == nil || !*agent.SecurityContext.RunAsNonRoot {
		t.Error("agent-install must run under the hardening floor like every other container")
	}

	// Deployment pools declare no agent and keep two init containers.
	plain := testBuilder(t).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok")
	if len(plain.Spec.InitContainers) != 2 {
		t.Errorf("without an Agent: want 2 init containers, got %d", len(plain.Spec.InitContainers))
	}
}

// Mounting is a pod property: the sidecar that performs it runs privileged and
// the shared workspace propagates, so the mount reaches the already-running
// workload. Both are off unless the pool asked, because the cost is a privileged
// container in every pod of that pool.
func TestBuildPod_MountCapabilityIsOffUnlessThePoolAsks(t *testing.T) {
	t.Parallel()
	plain := podFor(t, pool.Pool{ID: "web", Size: 1, Image: "runtime:latest", Port: 3000})
	sidecar := containerNamed(t, plain, ContainerProxy)
	worker := containerNamed(t, plain, ContainerWorkload)

	if sidecar.SecurityContext.Privileged != nil && *sidecar.SecurityContext.Privileged {
		t.Error("a pool that does not mount must not get a privileged sidecar")
	}
	if workspaceMountOf(t, sidecar).MountPropagation != nil || workspaceMountOf(t, worker).MountPropagation != nil {
		t.Error("no propagation without the capability")
	}
	if hasEnv(sidecar, workload.EnvMounts) {
		t.Error("the sidecar must not be told it can mount")
	}

	mounting := podFor(t, pool.Pool{ID: "sqfs", Size: 1, Image: "runtime:latest", Port: 3000, Mounts: true})
	sidecar = containerNamed(t, mounting, ContainerProxy)
	worker = containerNamed(t, mounting, ContainerWorkload)

	if sidecar.SecurityContext.Privileged == nil || !*sidecar.SecurityContext.Privileged {
		t.Error("mounting needs CAP_SYS_ADMIN: the sidecar must be privileged")
	}
	if sidecar.SecurityContext.RunAsUser == nil || *sidecar.SecurityContext.RunAsUser != 0 {
		t.Error("opening a loop device needs root")
	}
	// Bidirectional out of the sidecar, HostToContainer into the worker: that
	// pairing is what carries the mount across the container boundary.
	if p := workspaceMountOf(t, sidecar).MountPropagation; p == nil || *p != corev1.MountPropagationBidirectional {
		t.Errorf("sidecar propagation: got %v", p)
	}
	if p := workspaceMountOf(t, worker).MountPropagation; p == nil || *p != corev1.MountPropagationHostToContainer {
		t.Errorf("worker propagation: got %v", p)
	}
	if !hasEnv(sidecar, workload.EnvMounts) {
		t.Error("the sidecar must know it can mount, so a claim fails in the API and not with EPERM")
	}
}

func podFor(t *testing.T, p pool.Pool) *corev1.Pod {
	t.Helper()
	m := New(nil, []pool.Pool{p}, Config{Namespace: testNS, SidecarImage: "sidecar:latest",
		ShimImage: "shim:latest", RunAsUser: 65532, Naming: testNaming})
	return m.buildPod(&m.pools[0].Spec, p.ID, "pool-"+p.ID+"-aaaaa", "tok")
}

func containerNamed(t *testing.T, pod *corev1.Pod, name string) corev1.Container {
	t.Helper()
	for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %q", name)
	return corev1.Container{}
}

func workspaceMountOf(t *testing.T, c corev1.Container) corev1.VolumeMount {
	t.Helper()
	for _, m := range c.VolumeMounts {
		if m.Name == VolumeWorkspace {
			return m
		}
	}
	t.Fatalf("container %q does not mount the workspace", c.Name)
	return corev1.VolumeMount{}
}

func hasEnv(c corev1.Container, name string) bool {
	for _, e := range c.Env {
		if e.Name == name {
			return true
		}
	}
	return false
}

// With the node agent, a mounting pool's pods run nothing privileged and each
// carries its own workspace token.
func TestBuildPod_AgentMounts(t *testing.T) {
	t.Parallel()
	p := pool.Pool{ID: "sqfs", Size: 2, Image: "runtime:latest", Port: 3000, Mounts: true}
	m := New(nil, []pool.Pool{p}, Config{Namespace: testNS, SidecarImage: "sidecar:latest",
		ShimImage: "shim:latest", RunAsUser: 65532, Naming: testNaming, MountAgentPort: 9878})
	first := m.buildPod(&m.pools[0].Spec, p.ID, "pool-sqfs-aaaaa", "tok")
	second := m.buildPod(&m.pools[0].Spec, p.ID, "pool-sqfs-bbbbb", "tok")

	for _, c := range append(first.Spec.InitContainers, first.Spec.Containers...) {
		if sc := c.SecurityContext; sc != nil && sc.Privileged != nil && *sc.Privileged {
			t.Errorf("container %s is privileged with the mount agent", c.Name)
		}
	}
	sidecar := containerNamed(t, first, ContainerProxy)
	if p := workspaceMountOf(t, sidecar).MountPropagation; p == nil || *p != corev1.MountPropagationHostToContainer {
		t.Errorf("sidecar propagation = %v, want HostToContainer", p)
	}
	tokenOf := func(pod *corev1.Pod) string {
		if pod.Spec.Volumes[0].CSI == nil || pod.Spec.Volumes[0].CSI.Driver != mountagent.Driver {
			t.Fatalf("workspace = %+v, want the agent's inline volume", pod.Spec.Volumes[0].VolumeSource)
		}
		return pod.Spec.Volumes[0].CSI.VolumeAttributes[mountagent.AttributeToken]
	}
	if a, b := tokenOf(first), tokenOf(second); a == "" || a == b {
		t.Fatalf("warm pod tokens %q and %q: each pod needs its own", a, b)
	}
	var sidecarToken string
	for _, e := range sidecar.Env {
		if e.Name == mountagent.EnvToken {
			sidecarToken = e.Value
		}
	}
	if sidecarToken != tokenOf(first) {
		t.Errorf("sidecar token %q, want the workspace's %q", sidecarToken, tokenOf(first))
	}
	// Turning the agent on or off must replace a mounting pool's warm pods.
	if first.Annotations[annotationPoolSpecHash] == poolSpecHash(&p.Spec, Config{}) {
		t.Error("the pool spec hash ignores whether the agent serves the pool")
	}
}

// A warm pod holds no S3 key: claims bring grants, which its proxy redeems at
// the endpoint it was built with, so moving the endpoint replaces the pods.
func TestBuildPod_NoS3Keys(t *testing.T) {
	t.Setenv("S3_ACCESS_KEY_ID", "AKIDNEVERINPOD")
	t.Setenv("S3_SECRET_ACCESS_KEY", "secret-never-in-pod")
	withEndpoint := func(c *Config) { c.PresignEndpoint = "http://deployments:8080" }
	pod := testBuilder(t, withEndpoint).buildPod(mapperPool(), "std", "pool-std-x", "tok")

	encoded, _ := json.Marshal(pod)
	for _, key := range []string{"AKIDNEVERINPOD", "secret-never-in-pod", "S3_SECRET_ACCESS_KEY"} {
		if strings.Contains(string(encoded), key) {
			t.Errorf("the warm pod carries %q", key)
		}
	}
	if !strings.Contains(string(encoded), `"name":"PRESIGN_ENDPOINT","value":"http://deployments:8080"`) {
		t.Error("the proxy is not told where to redeem grants")
	}
	spec := mapperPool()
	if poolSpecHash(spec, Config{}) == poolSpecHash(spec, Config{PresignEndpoint: "http://deployments:8080"}) {
		t.Error("the pool spec hash ignores the grant endpoint")
	}
}

// A warm pod carries the agent it was built with, so a new agent image must
// replace it, or claims keep getting the old agent until the pool turns over.
func TestPoolSpecHash_AgentImage(t *testing.T) {
	spec := mapperPool()
	agent := func(image string) Config {
		return Config{Agent: Agent{Image: image, Source: "/sandbox", Dest: "/workspace/.sandbox"}}
	}

	if poolSpecHash(spec, agent("ghcr.io/open-runtimes/sandbox:0.3.0")) == poolSpecHash(spec, agent("ghcr.io/open-runtimes/sandbox:0.3.1")) {
		t.Error("the pool spec hash ignores the agent image, so warm pods keep the old agent")
	}
}

// The operator's pod security context reaches every warm pod alongside the
// default seccomp profile, and replaces the pool's warm pods when it changes;
// with none set, it adds nothing to the hash.
func TestBuildPod_OperatorPodSecurity(t *testing.T) {
	t.Parallel()
	security := corev1.PodSecurityContext{FSGroup: new(int64(2000))}
	pod := testBuilder(t, func(c *Config) { c.PodSecurityContext = security }).buildPod(mapperPool(), "std", "pool-std-x", "tok")
	if got := pod.Spec.SecurityContext; got.FSGroup == nil || *got.FSGroup != 2000 || got.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security = %+v, want fsGroup 2000 and RuntimeDefault seccomp", got)
	}
	other := corev1.PodSecurityContext{FSGroup: new(int64(3000))}
	if poolSpecHash(mapperPool(), Config{PodSecurityContext: security}) == poolSpecHash(mapperPool(), Config{PodSecurityContext: other}) {
		t.Error("a pod security change must replace warm pods")
	}
	encoded, _ := json.Marshal(mapperPool())
	// Pods built before the shim volume, or with service links on, are replaced.
	encoded = append(encoded, " shim-volume no-service-links"...)
	if want := fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)); poolSpecHash(mapperPool(), Config{}) != want {
		t.Error("with no pod security set the hash changed")
	}
}

// A consumer can have the workload see the volume elsewhere. The workload
// container alone moves: its shim, working directory and mount follow, and the
// shim is told where its FIFO is. Every other container keeps the workspace.
func TestBuildPod_WorkloadVolume(t *testing.T) {
	t.Parallel()
	builder := testBuilder(t, func(c *Config) {
		c.WorkloadVolume = func(*pool.Spec) string { return "/sandbox" }
	})
	pod := builder.buildPod(mapperPool(), "std", "pool-std-aabbc", "tok")
	worker := containerNamed(t, pod, ContainerWorkload)
	if want := []string{"/sandbox/" + shimName}; !slices.Equal(worker.Command, want) {
		t.Errorf("command = %v, want %v", worker.Command, want)
	}
	if worker.WorkingDir != "/sandbox" {
		t.Errorf("working dir = %q, want /sandbox", worker.WorkingDir)
	}
	if worker.VolumeMounts[0].Name != VolumeWorkspace || worker.VolumeMounts[0].MountPath != "/sandbox" {
		t.Errorf("workspace volume mount = %+v, want it at /sandbox", worker.VolumeMounts[0])
	}
	if !slices.Contains(worker.Env, corev1.EnvVar{Name: envSharedVolume, Value: "/sandbox"}) {
		t.Errorf("want %s=/sandbox in %v", envSharedVolume, worker.Env)
	}
	for _, c := range pod.Spec.InitContainers {
		for _, m := range c.VolumeMounts {
			if m.Name == VolumeWorkspace && m.MountPath != workspacePath {
				t.Errorf("container %s mounts the volume at %s, want %s", c.Name, m.MountPath, workspacePath)
			}
		}
	}

	plain := containerNamed(t, testBuilder(t).buildPod(mapperPool(), "std", "pool-std-aabbc", "tok"), ContainerWorkload)
	if plain.WorkingDir != workspacePath || plain.Command[0] != shimPath {
		t.Errorf("without a consumer volume: dir %q, command %v", plain.WorkingDir, plain.Command)
	}
	for _, e := range plain.Env {
		if e.Name == envSharedVolume {
			t.Errorf("the shim's default needs no %s", e.Name)
		}
	}
	moved := Config{WorkloadVolume: func(*pool.Spec) string { return "/sandbox" }}
	if poolSpecHash(mapperPool(), moved) == poolSpecHash(mapperPool(), Config{}) {
		t.Error("the hash must cover where the workload sees the volume")
	}
}
