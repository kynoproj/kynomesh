/*
Copyright 2026 The Kynoproj Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package agentdeploy

import (
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	kmv1 "github.com/kynoproj/kynomesh/pkg/apis/kynomesh/v1alpha1"
)

// Standard OpenTelemetry env vars read by the agent and broker SDKs.
const (
	envOTelServiceName        = "OTEL_SERVICE_NAME"
	envOTelResourceAttributes = "OTEL_RESOURCE_ATTRIBUTES"
)

// buildPodSpec composes the corev1.PodSpec from the AgentDeploy spec.
func buildPodSpec(ad *kmv1.AgentDeploy, image string, imagePullPolicy corev1.PullPolicy, defaultResources corev1.ResourceRequirements) corev1.PodSpec {
	encodedAgentDeploy := kmv1.EncodeAgentDeploy(ad)

	grace := kmv1.DefaultTerminationGracePeriodSeconds
	if ad.Spec.TerminationGracePeriodSeconds != nil {
		grace = *ad.Spec.TerminationGracePeriodSeconds
	}

	containers := []corev1.Container{newBrokerContainer(ad.Name, image, imagePullPolicy, encodedAgentDeploy, ad.Spec.BrokerContainer, grace, defaultResources)}
	containers = append(containers, ad.Spec.Sidecars...)

	// init-runtime first, then the user's init containers, then agent last:
	// agent runs as a native sidecar (restartPolicy: Always) and never
	// completes, so anything meant to prepare state for it must run before
	// it starts, not after.
	initContainers := []corev1.Container{
		newInitRuntimeContainer(image, imagePullPolicy, encodedAgentDeploy, ad.Spec.InitContainer, defaultResources),
	}
	initContainers = append(initContainers, ad.Spec.InitContainers...)
	initContainers = append(initContainers, newAgentContainer(ad))

	ps := corev1.PodSpec{
		Containers:     containers,
		InitContainers: initContainers,
		Volumes:        append([]corev1.Volume{kynomeshRunVolume()}, ad.Spec.Volumes...),
		Subdomain:      ad.HeadlessServiceName(),
	}
	ad.Spec.ApplyToPodSpec(&ps)

	if ps.TerminationGracePeriodSeconds == nil {
		ps.TerminationGracePeriodSeconds = &grace
	}

	// Common env goes on every container
	applyCommonEnv(ad, ps.Containers)
	applyCommonEnv(ad, ps.InitContainers)
	// Vol mount only goes on built-in containers:
	// - Init Containers: init-runtime (index 0) and agent (last, after any user init containers)
	// - Main container: broker
	applyRunVolMount(ps.Containers[:1])
	applyRunVolMount(ps.InitContainers[:1])
	applyRunVolMount(ps.InitContainers[len(ps.InitContainers)-1:])
	return ps
}

// applyCommonEnv injects the kynomesh common env vars into each container in cs.
func applyCommonEnv(ad *kmv1.AgentDeploy, cs []corev1.Container) {
	env := commonEnv(ad)
	for i := range cs {
		cs[i].Env = mergeEnv(cs[i].Env, env)
	}
}

// applyRunVolMount appends the kynomesh-run volume mount to each container in cs.
func applyRunVolMount(cs []corev1.Container) {
	mount := kynomeshRunMount()
	for i := range cs {
		cs[i].VolumeMounts = appendMountIfAbsent(cs[i].VolumeMounts, mount)
	}
}

// newAgentContainer builds the user's agent container as a K8s-native
// sidecar.
func newAgentContainer(ad *kmv1.AgentDeploy) corev1.Container {
	src := ad.Spec.Container
	c := corev1.Container{Name: kmv1.ContainerNameAgent}
	var readinessSpec, livenessSpec, startupSpec *kmv1.Probe
	if src != nil {
		c.Image = src.Image
		c.Command = src.Command
		c.Args = src.Args
		c.Env = src.Env
		c.EnvFrom = src.EnvFrom
		c.VolumeMounts = src.VolumeMounts
		c.Resources = src.Resources
		c.SecurityContext = src.SecurityContext
		if src.ImagePullPolicy != nil {
			c.ImagePullPolicy = *src.ImagePullPolicy
		}
		c.Ports = src.Ports
		readinessSpec = src.ReadinessProbe
		livenessSpec = src.LivenessProbe
		startupSpec = src.StartupProbe
	}
	c.ReadinessProbe = agentReadinessProbe(readinessSpec)
	c.LivenessProbe = agentLivenessProbe(livenessSpec)
	c.StartupProbe = agentStartupProbe(startupSpec)
	always := corev1.ContainerRestartPolicyAlways
	c.RestartPolicy = &always
	defaultOTelServiceName(&c, ad.Name)
	return c
}

// brokerDrainExec returns the preStop command for the broker container.
func brokerDrainExec() []string {
	return []string{kmv1.KynomeshBinaryPath, "drain"}
}

// agentProbeExec returns the exec command the agent container runs for
// startup, readiness, and liveness probes: the bundled probe binary speaks
// gRPC health over the broker UDS.
func agentProbeExec() []string {
	return []string{
		kmv1.ProbeBinaryPath,
		"--mode=grpc",
		"--socket=" + kmv1.BrokerGRPCSocketPath,
	}
}

func agentReadinessProbe(spec *kmv1.Probe) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: agentProbeExec()}},
		InitialDelaySeconds: kmv1.GetProbeInitialDelaySecondsOr(spec, kmv1.DefaultAgentReadinessInitialDelaySec),
		PeriodSeconds:       kmv1.GetProbePeriodSecondsOr(spec, kmv1.DefaultAgentReadinessPeriodSec),
		TimeoutSeconds:      kmv1.GetProbeTimeoutSecondsOr(spec, kmv1.DefaultAgentReadinessTimeoutSec),
		FailureThreshold:    kmv1.GetProbeFailureThresholdOr(spec, kmv1.DefaultAgentReadinessFailureThreshold),
		SuccessThreshold:    kmv1.GetProbeSuccessThresholdOr(spec, kmv1.DefaultAgentReadinessSuccessThreshold),
	}
}

func agentLivenessProbe(spec *kmv1.Probe) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: agentProbeExec()}},
		InitialDelaySeconds: kmv1.GetProbeInitialDelaySecondsOr(spec, kmv1.DefaultAgentLivenessInitialDelaySec),
		PeriodSeconds:       kmv1.GetProbePeriodSecondsOr(spec, kmv1.DefaultAgentLivenessPeriodSec),
		TimeoutSeconds:      kmv1.GetProbeTimeoutSecondsOr(spec, kmv1.DefaultAgentLivenessTimeoutSec),
		FailureThreshold:    kmv1.GetProbeFailureThresholdOr(spec, kmv1.DefaultAgentLivenessFailureThreshold),
		SuccessThreshold:    kmv1.GetProbeSuccessThresholdOr(spec, kmv1.DefaultAgentLivenessSuccessThreshold),
	}
}

func agentStartupProbe(spec *kmv1.Probe) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: agentProbeExec()}},
		InitialDelaySeconds: kmv1.GetProbeInitialDelaySecondsOr(spec, kmv1.DefaultAgentStartupInitialDelaySec),
		PeriodSeconds:       kmv1.GetProbePeriodSecondsOr(spec, kmv1.DefaultAgentStartupPeriodSec),
		TimeoutSeconds:      kmv1.GetProbeTimeoutSecondsOr(spec, kmv1.DefaultAgentStartupTimeoutSec),
		FailureThreshold:    kmv1.GetProbeFailureThresholdOr(spec, kmv1.DefaultAgentStartupFailureThreshold),
		SuccessThreshold:    kmv1.GetProbeSuccessThresholdOr(spec, kmv1.DefaultAgentStartupSuccessThreshold),
	}
}

// kynomeshRunVolume returns the tmpfs-backed Volume used by every
// AgentDeploy pod.
func kynomeshRunVolume() corev1.Volume {
	return corev1.Volume{
		Name: kmv1.VolumeNameKynomeshRun,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory,
			},
		},
	}
}

// kynomeshRunMount returns the per-container mount for the shared
// kynomesh-run volume.
func kynomeshRunMount() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      kmv1.VolumeNameKynomeshRun,
		MountPath: kmv1.KynomeshRunPath,
	}
}

// appendMountIfAbsent adds m to mounts unless an entry with the same
// Name is already present.
func appendMountIfAbsent(mounts []corev1.VolumeMount, m corev1.VolumeMount) []corev1.VolumeMount {
	for _, existing := range mounts {
		if existing.Name == m.Name {
			return mounts
		}
	}
	return append(mounts, m)
}

// commonEnv returns the env vars every AgentDeploy container receives:
// NAMESPACE and POD_NAME via the downward API, plus AGENTSET_NAME and
// AGENTDEPLOY_NAME sourced directly from the AgentDeploy object.
func commonEnv(ad *kmv1.AgentDeploy) []corev1.EnvVar {
	return []corev1.EnvVar{
		{
			Name: kmv1.EnvNamespace,
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
			},
		},
		{
			Name: kmv1.EnvPodName,
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			},
		},
		{Name: kmv1.EnvAgentSetName, Value: ad.Spec.AgentSetName},
		{Name: kmv1.EnvAgentDeployName, Value: ad.Spec.Name},
	}
}

// defaultOTelServiceName sets OTEL_SERVICE_NAME on c unless the user already
// chose a name there, directly or as service.name in OTEL_RESOURCE_ATTRIBUTES,
// which OTEL_SERVICE_NAME would override. It copies Env so the AgentDeploy spec
// is not modified.
func defaultOTelServiceName(c *corev1.Container, name string) {
	for _, e := range c.Env {
		if e.Name == envOTelServiceName {
			return
		}
		if e.Name == envOTelResourceAttributes && hasOTelServiceName(e.Value) {
			return
		}
	}
	env := make([]corev1.EnvVar, 0, len(c.Env)+1)
	env = append(env, c.Env...)
	c.Env = append(env, corev1.EnvVar{Name: envOTelServiceName, Value: name})
}

// hasOTelServiceName reports whether a comma-separated OTEL_RESOURCE_ATTRIBUTES
// value sets service.name.
func hasOTelServiceName(attrs string) bool {
	for _, kv := range strings.Split(attrs, ",") {
		if strings.HasPrefix(strings.TrimSpace(kv), "service.name=") {
			return true
		}
	}
	return false
}

// mergeEnv returns existing with overrides applied: any entry in overrides
// replaces an entry in existing with the same Name, and anything not already
// present is appended. overrides wins - used here to guarantee the controller's
// downward-API env can't be shadowed by user-supplied values.
func mergeEnv(existing, overrides []corev1.EnvVar) []corev1.EnvVar {
	overrideByName := make(map[string]corev1.EnvVar, len(overrides))
	for _, o := range overrides {
		overrideByName[o.Name] = o
	}
	out := make([]corev1.EnvVar, 0, len(existing)+len(overrides))
	seen := make(map[string]struct{}, len(existing))
	for _, e := range existing {
		if o, ok := overrideByName[e.Name]; ok {
			out = append(out, o)
		} else {
			out = append(out, e)
		}
		seen[e.Name] = struct{}{}
	}
	for _, o := range overrides {
		if _, ok := seen[o.Name]; ok {
			continue
		}
		out = append(out, o)
	}
	return out
}

// newBrokerContainer builds the broker sidecar.
func newBrokerContainer(adName, image string, pullPolicy corev1.PullPolicy, encodedAgentDeploy string, tmpl *kmv1.ContainerTemplate, graceSeconds int64, defaultResources corev1.ResourceRequirements) corev1.Container {
	c := corev1.Container{
		Name:            kmv1.ContainerNameAgentBroker,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Args:            []string{"broker"},
		Env: []corev1.EnvVar{
			{Name: kmv1.EnvAgentDeployObject, Value: encodedAgentDeploy},
			{Name: kmv1.EnvTerminationGraceSeconds, Value: strconv.FormatInt(graceSeconds, 10)},
		},
		Ports: []corev1.ContainerPort{
			{
				Name:          "broker",
				ContainerPort: kmv1.AgentBrokerPort,
				Protocol:      corev1.ProtocolTCP,
			},
			{
				Name:          "introspect",
				ContainerPort: kmv1.AgentBrokerIntrospectionPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
	}
	c.ReadinessProbe = brokerReadinessProbe()
	c.LivenessProbe = brokerLivenessProbe()
	// preStop drains in-flight requests before the broker is terminated.
	c.Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{Command: brokerDrainExec()},
		},
	}
	if tmpl != nil {
		tmpl.ApplyToContainer(&c)
	}
	defaultOTelServiceName(&c, adName+"-broker")
	kmv1.ApplyDefaultResourcesIfMissing(&c, defaultResources)
	return c
}

// brokerHTTPGet builds an HTTPS GET probe handler against the broker's own
// introspection port.
func brokerHTTPGet(path string) corev1.ProbeHandler {
	return corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path:   path,
			Port:   intstr.FromString("introspect"),
			Scheme: corev1.URISchemeHTTPS,
		},
	}
}

// brokerReadinessProbe gates readiness on the broker's /readyz.
func brokerReadinessProbe() *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        brokerHTTPGet("/readyz"),
		InitialDelaySeconds: kmv1.DefaultBrokerReadinessInitialDelaySec,
		PeriodSeconds:       kmv1.DefaultBrokerReadinessPeriodSec,
		TimeoutSeconds:      kmv1.DefaultBrokerReadinessTimeoutSec,
		FailureThreshold:    kmv1.DefaultBrokerReadinessFailureThreshold,
		SuccessThreshold:    kmv1.DefaultBrokerReadinessSuccessThreshold,
	}
}

// brokerLivenessProbe restarts the broker if its /healthz stops responding.
func brokerLivenessProbe() *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        brokerHTTPGet("/healthz"),
		InitialDelaySeconds: kmv1.DefaultBrokerLivenessInitialDelaySec,
		PeriodSeconds:       kmv1.DefaultBrokerLivenessPeriodSec,
		TimeoutSeconds:      kmv1.DefaultBrokerLivenessTimeoutSec,
		FailureThreshold:    kmv1.DefaultBrokerLivenessFailureThreshold,
		SuccessThreshold:    kmv1.DefaultBrokerLivenessSuccessThreshold,
	}
}

// newInitRuntimeContainer builds the init container that prepares /var/run/kynomesh.
func newInitRuntimeContainer(image string, pullPolicy corev1.PullPolicy, encodedAgentDeploy string, tmpl *kmv1.ContainerTemplate, defaultResources corev1.ResourceRequirements) corev1.Container {
	c := corev1.Container{
		Name:            kmv1.ContainerNameInitRuntime,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Args:            []string{"init-runtime"},
		Env: []corev1.EnvVar{
			{Name: kmv1.EnvAgentDeployObject, Value: encodedAgentDeploy},
		},
	}
	if tmpl != nil {
		tmpl.ApplyToContainer(&c)
	}
	kmv1.ApplyDefaultResourcesIfMissing(&c, defaultResources)
	return c
}
