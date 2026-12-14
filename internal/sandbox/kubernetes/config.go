package kubernetes

import (
	"orchestrator/internal/artifact"
	"orchestrator/internal/config"
	"orchestrator/internal/deployment"
	"orchestrator/internal/kube"
	"orchestrator/internal/observability"
	"orchestrator/internal/pool"
	"orchestrator/internal/sandbox"
	"orchestrator/internal/warm"
	"orchestrator/internal/workload"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	defaultNamespace       = "orchestrator"
	defaultRunAsUser       = 65532 // distroless "nonroot"
	defaultSandboxDomain   = "localhost"
	defaultLeaderLeaseName = "sandbox-service-leader"

	defaultOrphanTTL = 60 * time.Second

	// workspacePath mirrors internal/warm's workspace mount.
	workspacePath = config.DefaultWorkspace
	// agentPath is where the agent-install container drops the sandbox agent,
	// and therefore the default command a sandbox execs (pkg/sandbox).
	agentPath = workspacePath + "/" + sandbox.AgentName
	// volumePath is where a linked sandbox's workload sees its volume, and
	// workspaceTarget the directory in it its workspace links to: a mount
	// the sidecar makes there shows through at the workspace, which a mount
	// on the volume's root would not under gVisor.
	volumePath      = "/sandbox"
	workspaceDir    = "workspace"
	workspaceTarget = volumePath + "/" + workspaceDir
	// homePath is HOME for the workload: writable, and outside the workspace
	// so caches and dotfiles do not land among the user's files.
	homePath = "/tmp"

	// sandboxCPUBurst is how many times its declared cores a sandbox may use.
	sandboxCPUBurst = 2
)

// Config holds configuration for the Kubernetes sandbox orchestrator.
type Config struct {
	// Notifier posts sandboxes' end callbacks; nil takes sandbox.NewNotifier.
	Notifier        *sandbox.Notifier
	SidecarImage    string // workload-sidecar (proxy) image (set by the caller)
	ShimImage       string // pool-shim image for the shim-install init container (set by the caller)
	PresignEndpoint string // service that redeems claims' S3 grants (PRESIGN_ENDPOINT)
	// AgentImage publishes the binary that serves the sandbox contract. It is
	// copied out of this image into every warm pod's workspace, which is what
	// lets a pool run an ordinary runtime image.
	AgentImage string
	// AgentPrewarm starts the agent in every warm pod before its claim, so it
	// lists the image while the pod waits rather than while a create does.
	// It needs an agent that reads the claim itself (open-runtimes/sandbox#19):
	// an older one would never read it, and every claim would time out.
	AgentPrewarm bool
	Pools        []pool.Pool // configured sandbox pools (set by the caller from SANDBOX_POOLS_JSON)

	Kubeconfig             string
	Context                string // kubeconfig context to pin; empty uses current-context
	Namespace              string
	SidecarImagePullPolicy string
	WorkerImagePullPolicy  string
	RunAsUser              int64

	// Overcommit derives warm-pod requests from declared limits (internal/kube).
	Overcommit kube.Overcommit
	// Tolerations are stamped on every warm pod (internal/kube).
	Tolerations []corev1.Toleration
	// NodeSelector pins every warm pod to a node pool (internal/kube).
	NodeSelector map[string]string
	// PinNodes is how many nodes a placement key prefers (kube.Pin); 0 is off.
	PinNodes int
	// PodSecurityContext is stamped on every warm pod (kube.PodSecurity).
	PodSecurityContext corev1.PodSecurityContext
	// RuntimeClasses maps isolation tiers (gvisor, kata) to the RuntimeClass
	// stamped on warm pods (KUBE_RUNTIME_CLASSES). Untrusted, model-generated
	// code is the expected sandbox workload, so gvisor or kata is the right
	// choice for a sandbox pool even though runc is the platform default.
	RuntimeClasses map[string]string
	// MountAgentPort: see the jobs backend's Config.
	MountAgentPort int

	// SandboxDomain is the wildcard domain sandboxes are reached at:
	// s-{token}.{SandboxDomain}. One HTTPRoute for *.{SandboxDomain} backs it
	// (operator config, in the chart) — there is no per-sandbox route to
	// program, so a create is as fast as the claim.
	SandboxDomain string
	// Scheme is the URL scheme handed back to callers (https where the gateway
	// terminates TLS).
	Scheme string
	// PreviewDomain is the public wildcard domain a sandbox's extra ports are
	// shared at: p-{previewToken}-{port}.{PreviewDomain}, served by the sandbox
	// proxy's preview listener behind its own route. Empty disables previews:
	// no preview URLs are handed out.
	PreviewDomain string
	// PreviewScheme is the scheme preview URLs carry (https by default: they
	// are public, behind a gateway that terminates TLS).
	PreviewScheme string

	OrphanTTL time.Duration // discard claimed-but-unlabeled pods (crashed mid-claim) after this

	// LeaderElection gates claimed-sandbox lifecycle (idle expiry) to one
	// replica; bare inventory is independently leader-elected by pool-controller.
	LeaderElection kube.LeaderElectionConfig

	// Metrics receives K8s API, leadership, and warm-pool telemetry. Set by
	// the caller (not the environment); may be nil in tests.
	Metrics *observability.Metrics
}

// LoadConfigFromEnv loads orchestrator configuration from environment
// variables. SidecarImage, ShimImage, and Pools are provided by the caller.
func LoadConfigFromEnv() (Config, error) {
	classes, err := kube.ParseRuntimeClasses(config.GetEnv("KUBE_RUNTIME_CLASSES", ""))
	if err != nil {
		return Config{}, err
	}
	tolerations, err := kube.TolerationsFromEnv()
	if err != nil {
		return Config{}, err
	}
	nodeSelector, err := kube.NodeSelectorFromEnv()
	if err != nil {
		return Config{}, err
	}
	podSecurity, err := kube.PodSecurityContextFromEnv()
	if err != nil {
		return Config{}, err
	}
	return Config{
		Kubeconfig:             config.GetEnv("KUBECONFIG", ""),
		PresignEndpoint:        config.GetEnv(artifact.EnvPresignEndpoint, ""),
		Context:                config.GetEnv("KUBE_CONTEXT", ""),
		Namespace:              config.GetEnv("KUBE_NAMESPACE", defaultNamespace),
		SidecarImagePullPolicy: config.GetEnv("KUBE_SIDECAR_IMAGE_PULL_POLICY", ""),
		WorkerImagePullPolicy:  config.GetEnv("KUBE_WORKER_IMAGE_PULL_POLICY", ""),
		RunAsUser:              int64(config.GetIntEnv("KUBE_RUN_AS_USER", defaultRunAsUser)),
		Overcommit:             kube.OvercommitFromEnv(),
		Tolerations:            tolerations,
		NodeSelector:           nodeSelector,
		PinNodes:               config.GetIntEnv("KUBE_WORKLOAD_PIN_NODES", 0),
		PodSecurityContext:     podSecurity,
		RuntimeClasses:         classes,
		MountAgentPort:         config.GetIntEnv("KUBE_MOUNT_AGENT_PORT", 0),

		AgentImage:    config.GetEnv("SANDBOX_AGENT_IMAGE", sandbox.AgentImage),
		AgentPrewarm:  config.GetBoolEnv("SANDBOX_AGENT_PREWARM", false),
		SandboxDomain: config.GetEnv("SANDBOX_DOMAIN", defaultSandboxDomain),
		Scheme:        config.GetEnv("SANDBOX_SCHEME", "http"),
		PreviewDomain: config.GetEnv("SANDBOX_PREVIEW_DOMAIN", ""),
		PreviewScheme: config.GetEnv("SANDBOX_PREVIEW_SCHEME", "https"),
		OrphanTTL:     config.GetDurationEnv("SANDBOX_ORPHAN_TTL", defaultOrphanTTL),

		LeaderElection: kube.LeaderElectionConfig{
			Enabled:       config.GetBoolEnv("KUBE_LEADER_ELECTION", false),
			LeaseName:     config.GetEnv("KUBE_LEADER_LEASE_NAME", defaultLeaderLeaseName),
			Identity:      config.GetEnv("KUBE_LEADER_IDENTITY", ""),
			LeaseDuration: config.GetDurationEnv("KUBE_LEADER_LEASE_DURATION", 15*time.Second),
			RenewDeadline: config.GetDurationEnv("KUBE_LEADER_RENEW_DEADLINE", 10*time.Second),
			RetryPeriod:   config.GetDurationEnv("KUBE_LEADER_RETRY_PERIOD", 2*time.Second),
		},
	}, nil
}

func (c *Config) applyDefaults() {
	if c.Namespace == "" {
		c.Namespace = defaultNamespace
	}
	if c.RunAsUser <= 0 {
		c.RunAsUser = defaultRunAsUser
	}
	if c.AgentImage == "" {
		c.AgentImage = sandbox.AgentImage
	}
	if c.SandboxDomain == "" {
		c.SandboxDomain = defaultSandboxDomain
	}
	if c.Scheme == "" {
		c.Scheme = "http"
	}
	if c.PreviewScheme == "" {
		c.PreviewScheme = "https"
	}
	if c.OrphanTTL <= 0 {
		c.OrphanTTL = defaultOrphanTTL
	}
	if c.RuntimeClasses == nil {
		c.RuntimeClasses, _ = kube.ParseRuntimeClasses("")
	}
	if c.LeaderElection.Enabled {
		c.LeaderElection.ApplyDefaults(defaultLeaderLeaseName)
	}
}

// addressing is the sandbox host grammar (pkg/sandbox), which both renders
// these URLs and is what the sandbox proxy reads them back with.
func (c *Config) addressing() sandbox.Addressing {
	return sandbox.Addressing{Domain: c.SandboxDomain, Scheme: c.Scheme}
}

// previewAddressing is the public preview grammar. A zero Domain renders no
// URLs, which is how an unconfigured preview domain stays off.
func (c *Config) previewAddressing() sandbox.Addressing {
	return sandbox.Addressing{Domain: c.PreviewDomain, Scheme: c.PreviewScheme, Prefix: sandbox.PreviewPrefix}
}

// warmConfig projects the sandbox config onto the warm-pool manager's.
func (c *Config) warmConfig() warm.Config {
	return warm.Config{
		Namespace:              c.Namespace,
		SidecarImage:           c.SidecarImage,
		ShimImage:              c.ShimImage,
		PresignEndpoint:        c.PresignEndpoint,
		SidecarImagePullPolicy: c.SidecarImagePullPolicy,
		WorkerImagePullPolicy:  c.WorkerImagePullPolicy,
		RunAsUser:              c.RunAsUser,
		Overcommit:             c.Overcommit,
		// A sandbox is capped at twice the cores it was sized for: it runs
		// untrusted code on the build pool, and gVisor reports the quota as
		// its core count (runsc cpu-num-from-quota). At the declared cores,
		// the agent's filesystem walk and restore ran 5-8x slower under
		// gVisor (a 69k-file save walk took 27-42 s at 0.5 cores).
		CPULimit:           true,
		CPUBurst:           sandboxCPUBurst,
		Tolerations:        c.Tolerations,
		NodeSelector:       c.NodeSelector,
		PodSecurityContext: c.PodSecurityContext,
		RuntimeClasses:     c.RuntimeClasses,
		MountAgentPort:     c.MountAgentPort,
		OrphanTTL:          c.OrphanTTL,
		Naming:             naming(),
		Metrics:            c.Metrics,
		LeaderElection:     c.LeaderElection,
		// A poolless sandbox's pool exists only in its own spec, so no declared
		// pool's reconcile would ever reap it.
		ReapUnpooled: true,

		// Every sandbox pool gets the agent, so a pool's image needs to serve
		// nothing itself; the agent is told which port to listen on and where the
		// workspace is.
		Agent: warm.Agent{Image: c.AgentImage, Source: sandbox.AgentSource, Dest: agentPath},
		WorkloadEnv: func(p *pool.Spec) map[string]string {
			env := map[string]string{
				"SANDBOX_PORT":      strconv.Itoa(p.Port),
				"SANDBOX_WORKSPACE": workspacePath,
			}
			if linked(p) {
				env["SANDBOX_WORKSPACE_TARGET"] = workspaceTarget
			}
			// A hardened workload runs as a uid the image has no passwd entry
			// for, so HOME falls back to / on a read-only root and every tool
			// that keeps state there (npm's cache, bun's installer, git config)
			// fails. /tmp is the writable scratch volume. An isolated workload
			// keeps its image's user, and that user's own HOME.
			if !isolated(p) {
				env["HOME"] = homePath
			}
			// Only where the agent is what a claim runs: a pool with its own
			// command would be prewarmed for nothing.
			if c.AgentPrewarm && p.Command == "" {
				env[workload.EnvShimPrewarm] = agentIn(p)
			}
			return env
		},
		// A sandbox is a workspace people install software into: apt, npm -g,
		// curl | bash. Under a sandboxed kernel (gVisor, Kata) it runs as its
		// image's user on a writable root, as on Docker; the runtime is the
		// isolation boundary. Under runc it keeps the hardened context.
		WorkloadVolume: func(p *pool.Spec) string {
			if linked(p) {
				return volumePath
			}
			return ""
		},
		WorkloadSecurity: func(p *pool.Spec) *corev1.SecurityContext {
			if !isolated(p) {
				return nil
			}
			return kube.WorkloadSecurityContext()
		},
	}
}

// linked reports whether a sandbox's workspace is a link into its volume, at
// volumePath, rather than the volume itself: any pod under a kernel that lets
// the agent make the link on a writable root. The volume also holds what the
// pod runs the sandbox with (the shim, its FIFO and log, the agent), and the
// link keeps those out of the user's workspace; in a pod that can mount, a
// mount at the volume's "workspace" also shows at the workspace.
func linked(p *pool.Spec) bool {
	return isolated(p)
}

// volumeFiles is what the pod keeps at its volume's root to run the sandbox:
// the agent, the shim's directory (internal/warm's shimName), its FIFO and its
// log. They are the pod's, not the sandbox's, so a capture never holds them.
func volumeFiles() []string {
	return []string{sandbox.AgentName, ".pool", workload.ShimFIFOName, workload.ShimLogName}
}

// volumeIn is where the workload of a pod of this shape sees its volume.
func volumeIn(p *pool.Spec) string {
	if linked(p) {
		return volumePath
	}
	return workspacePath
}

// workspaceIn is the workspace the workload's user sees, by the path its
// command starts in: the link's target in a linked pod, the volume otherwise.
func workspaceIn(p *pool.Spec) string {
	if linked(p) {
		return workspaceTarget
	}
	return workspacePath
}

// artifactDir is where a claim's artifact paths resolve in the volume: the
// workspace users see, which in a linked pod is a directory of it.
func artifactDir(p *pool.Spec) string {
	if linked(p) {
		return workspaceDir
	}
	return ""
}

// agentIn is the agent's path in the workload of a pod of this shape.
func agentIn(p *pool.Spec) string {
	return volumeIn(p) + "/" + sandbox.AgentName
}

// isolated reports whether a sandbox runs under a sandboxed kernel, which lets
// it keep its image's user and a writable root.
func isolated(p *pool.Spec) bool {
	return p.RuntimeClass == deployment.RuntimeClassGvisor || p.RuntimeClass == deployment.RuntimeClassKata
}
