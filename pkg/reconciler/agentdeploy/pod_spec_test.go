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
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	kmv1 "github.com/kynoproj/kynomesh/pkg/apis/kynomesh/v1alpha1"
)

func TestBuildPodSpec_BrokerIsFirstMainContainer(t *testing.T) {
	// Main containers are [broker, ...user sidecars]. The agent lives
	// in init containers as a K8s-native sidecar (restartPolicy=Always).
	ad := newAgentDeploy("greeter", 1)
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	require.GreaterOrEqual(t, len(ps.Containers), 1)
	broker := ps.Containers[0]
	assert.Equal(t, kmv1.ContainerNameAgentBroker, broker.Name)
	assert.Equal(t, testBrokerImage, broker.Image)
	assert.Empty(t, broker.Command, "Command must be unset so the Dockerfile ENTRYPOINT is used")
	assert.Equal(t, []string{"broker"}, broker.Args)
	// Broker exposes two ports: the main A2A port and the introspection
	// port for /metrics, /healthz, /readyz.
	require.Len(t, broker.Ports, 2)
	gotPorts := map[string]int32{}
	for _, p := range broker.Ports {
		gotPorts[p.Name] = p.ContainerPort
	}
	assert.Equal(t, int32(kmv1.AgentBrokerPort), gotPorts["broker"])
	assert.Equal(t, int32(kmv1.AgentBrokerIntrospectionPort), gotPorts["introspect"])

	// The agent must NOT appear in main containers.
	for _, c := range ps.Containers {
		assert.NotEqual(t, kmv1.ContainerNameAgent, c.Name,
			"agent must live in init containers as a sidecar, not in main containers")
	}
}

func TestBuildPodSpec_BrokerImageInHash(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	a := buildPodSpec(ad, "image-a", "", corev1.ResourceRequirements{})
	b := buildPodSpec(ad, "image-b", "", corev1.ResourceRequirements{})
	// Different broker images must produce different pod specs so the
	// hash-based drift detector rolls pods when the controller is upgraded.
	assert.NotEqual(t, a, b)
}

func TestBuildPodSpec_PreservesUserSidecarsAfterBroker(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	require.Len(t, ps.Containers, 2)
	assert.Equal(t, kmv1.ContainerNameAgentBroker, ps.Containers[0].Name)
	assert.Equal(t, "user-sidecar", ps.Containers[1].Name)
}

func TestBuildPodSpec_AgentRunsAsSidecarInitContainer(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	// Init containers: [init-runtime, agent (sidecar)] - agent is last since
	// no user init containers were configured.
	require.GreaterOrEqual(t, len(ps.InitContainers), 2)
	agent := ps.InitContainers[len(ps.InitContainers)-1]
	assert.Equal(t, kmv1.ContainerNameAgent, agent.Name)
	require.NotNil(t, agent.RestartPolicy, "agent must carry an explicit RestartPolicy to be a sidecar")
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *agent.RestartPolicy,
		"sidecar containers require RestartPolicy=Always")

	// The agent must carry the downward-API env and the kynomesh-run
	// mount - stamped by newAgentContainer.
	assert.NotNil(t, findEnv(agent.Env, kmv1.EnvNamespace), "agent must have NAMESPACE downward-API env")
	assert.NotNil(t, findEnv(agent.Env, kmv1.EnvPodName), "agent must have POD_NAME downward-API env")
	var hasMount bool
	for _, m := range agent.VolumeMounts {
		if m.Name == kmv1.VolumeNameKynomeshRun {
			hasMount = true
		}
	}
	assert.True(t, hasMount, "agent sidecar must mount kynomesh-run so it can serve over the shared UDS")
}

func TestBuildPodSpec_InjectsKynomeshRunVolume(t *testing.T) {
	// The volume is tmpfs-backed so the broker's UDS socket lives in
	// memory, not on disk. Exactly one copy must appear; appearing
	// multiple times would fail pod admission.
	ad := newAgentDeploy("greeter", 1)
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	var got *corev1.Volume
	matches := 0
	for i := range ps.Volumes {
		if ps.Volumes[i].Name == kmv1.VolumeNameKynomeshRun {
			matches++
			got = &ps.Volumes[i]
		}
	}
	require.Equal(t, 1, matches, "kynomesh-run volume must be present exactly once")
	require.NotNil(t, got.EmptyDir, "expected an EmptyDir source")
	assert.Equal(t, corev1.StorageMediumMemory, got.EmptyDir.Medium,
		"emptyDir must use tmpfs so the UDS socket doesn't touch disk")
}

func TestBuildPodSpec_MountsKynomeshRunOnControllerOwnedContainersOnly(t *testing.T) {
	// kynomesh-run mounts on broker, init-runtime, and the agent sidecar only;
	// user sidecars and user init containers don't get it.
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "init-1", Image: "busybox"}}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	checkMount := func(t *testing.T, mounts []corev1.VolumeMount, owner string) {
		t.Helper()
		matches := 0
		for _, m := range mounts {
			if m.Name == kmv1.VolumeNameKynomeshRun {
				matches++
				assert.Equal(t, kmv1.KynomeshRunPath, m.MountPath,
					"%s must mount kynomesh-run at the canonical path", owner)
			}
		}
		assert.Equal(t, 1, matches, "%s must have exactly one kynomesh-run mount", owner)
	}
	checkNoMount := func(t *testing.T, mounts []corev1.VolumeMount, owner string) {
		t.Helper()
		for _, m := range mounts {
			assert.NotEqual(t, kmv1.VolumeNameKynomeshRun, m.Name,
				"%s must not carry the kynomesh-run mount", owner)
		}
	}

	// Main containers: broker + user-sidecar.
	require.Len(t, ps.Containers, 2)
	checkMount(t, ps.Containers[0].VolumeMounts, kmv1.ContainerNameAgentBroker)
	checkNoMount(t, ps.Containers[1].VolumeMounts, "user-sidecar")

	// Init containers: [init-runtime, init-1, agent (sidecar)] - agent runs
	// last so user init containers can prepare state before it starts.
	require.Len(t, ps.InitContainers, 3)
	assert.Equal(t, kmv1.ContainerNameInitRuntime, ps.InitContainers[0].Name)
	checkMount(t, ps.InitContainers[0].VolumeMounts, kmv1.ContainerNameInitRuntime)

	assert.Equal(t, "init-1", ps.InitContainers[1].Name)
	checkNoMount(t, ps.InitContainers[1].VolumeMounts, "user-init")

	assert.Equal(t, kmv1.ContainerNameAgent, ps.InitContainers[2].Name)
	checkMount(t, ps.InitContainers[2].VolumeMounts, kmv1.ContainerNameAgent)
}

func TestBuildPodSpec_CommonEnvOnUserContainers(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "user-init", Image: "busybox"}}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	sidecar := ps.Containers[1]
	require.Equal(t, "user-sidecar", sidecar.Name)
	userInit := ps.InitContainers[1]
	require.Equal(t, "user-init", userInit.Name)

	for _, c := range []corev1.Container{sidecar, userInit} {
		assert.NotNil(t, findEnv(c.Env, kmv1.EnvNamespace), "%s must get NAMESPACE", c.Name)
		assert.NotNil(t, findEnv(c.Env, kmv1.EnvPodName), "%s must get POD_NAME", c.Name)
		assert.NotNil(t, findEnv(c.Env, kmv1.EnvAgentSetName), "%s must get AGENTSET_NAME", c.Name)
		if e := findEnv(c.Env, kmv1.EnvAgentDeployName); assert.NotNil(t, e, "%s must get AGENTDEPLOY_NAME", c.Name) {
			assert.Equal(t, ad.Spec.Name, e.Value)
		}
		// Common env must NOT drag the kynomesh-run mount along.
		for _, m := range c.VolumeMounts {
			assert.NotEqual(t, kmv1.VolumeNameKynomeshRun, m.Name, "%s must not get the kynomesh-run mount", c.Name)
		}
	}
}

func TestBuildPodSpec_CommonEnvWinsOverUserEnvInUserContainers(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{
		Name:  "user-sidecar",
		Image: "busybox",
		Env:   []corev1.EnvVar{{Name: kmv1.EnvAgentSetName, Value: "user-override"}},
	}}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
	sidecar := ps.Containers[1]

	e := findEnv(sidecar.Env, kmv1.EnvAgentSetName)
	require.NotNil(t, e)
	assert.Equal(t, ad.Spec.AgentSetName, e.Value,
		"kynomesh common env must override a user-supplied entry of the same name")
	// The common env var appears exactly once (user entry replaced, not duplicated).
	count := 0
	for _, ev := range sidecar.Env {
		if ev.Name == kmv1.EnvAgentSetName {
			count++
		}
	}
	assert.Equal(t, 1, count, "no duplicate common env var")
}

func TestBuildPodSpec_InitContainerOrder(t *testing.T) {
	// Init containers come out as [init-runtime, ...user init containers, agent (sidecar)].
	// Agent runs last since it's a native sidecar that never completes - anything
	// meant to prepare state for it must run before it starts, not after.
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.InitContainers = []corev1.Container{{Name: "user-init", Image: "busybox"}}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
	require.Len(t, ps.InitContainers, 3)

	initRuntime := ps.InitContainers[0]
	assert.Equal(t, kmv1.ContainerNameInitRuntime, initRuntime.Name)
	assert.Equal(t, testBrokerImage, initRuntime.Image, "must reuse the broker image - they share the kynomesh binary")
	assert.Equal(t, []string{"init-runtime"}, initRuntime.Args)
	require.Len(t, initRuntime.VolumeMounts, 1)
	assert.Equal(t, kmv1.VolumeNameKynomeshRun, initRuntime.VolumeMounts[0].Name)
	assert.Equal(t, kmv1.KynomeshRunPath, initRuntime.VolumeMounts[0].MountPath)

	assert.Equal(t, "user-init", ps.InitContainers[1].Name)

	agent := ps.InitContainers[2]
	assert.Equal(t, kmv1.ContainerNameAgent, agent.Name)
	require.NotNil(t, agent.RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *agent.RestartPolicy)
}

func TestBuildPodSpec_PreservesUserVolumesAlongsideKynomeshRun(t *testing.T) {
	userVol := corev1.Volume{
		Name:         "user-config",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Volumes = []corev1.Volume{userVol}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	names := make(map[string]int, len(ps.Volumes))
	for _, v := range ps.Volumes {
		names[v.Name]++
	}
	assert.Equal(t, 1, names[kmv1.VolumeNameKynomeshRun])
	assert.Equal(t, 1, names["user-config"])
}

func TestAppendMountIfAbsent_IdempotentOnNameMatch(t *testing.T) {
	existing := []corev1.VolumeMount{
		{Name: kmv1.VolumeNameKynomeshRun, MountPath: "/custom/path"},
	}
	got := appendMountIfAbsent(existing, kynomeshRunMount())
	require.Len(t, got, 1)
	assert.Equal(t, "/custom/path", got[0].MountPath, "user-supplied mount path must be preserved")
}

// brokerFromSpec finds the broker container in ps.Containers. After
// the agent moved to init containers, the broker is at index 0.
func brokerFromSpec(t *testing.T, ps corev1.PodSpec) corev1.Container {
	t.Helper()
	for _, c := range ps.Containers {
		if c.Name == kmv1.ContainerNameAgentBroker {
			return c
		}
	}
	t.Fatalf("broker container not found in ps.Containers")
	return corev1.Container{}
}

func TestBuildPodSpec_BrokerCarriesEncodedAgentDeployEnv(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	broker := brokerFromSpec(t, ps)
	env := findEnv(broker.Env, kmv1.EnvAgentDeployObject)
	require.NotNil(t, env, "broker container must carry %s", kmv1.EnvAgentDeployObject)
	require.NotEmpty(t, env.Value, "env value must be a base64-encoded JSON payload")

	// Decode → JSON unmarshal → must match SimpleCopy().
	raw, err := base64.StdEncoding.DecodeString(env.Value)
	require.NoError(t, err, "value must be valid base64")

	var got kmv1.AgentDeploy
	require.NoError(t, json.Unmarshal(raw, &got), "decoded payload must be valid AgentDeploy JSON")
	assert.Equal(t, ad.SimpleCopy(), got)
}

func TestBuildPodSpec_AgentDeployEnvOnlyOnBrokerAndInit(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "user-init", Image: "busybox"}}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	for i, c := range ps.Containers {
		got := findEnv(c.Env, kmv1.EnvAgentDeployObject)
		if c.Name == kmv1.ContainerNameAgentBroker {
			assert.NotNil(t, got, "main container %d (%s) must have %s", i, c.Name, kmv1.EnvAgentDeployObject)
		} else {
			assert.Nil(t, got, "main container %d (%s) must NOT have %s", i, c.Name, kmv1.EnvAgentDeployObject)
		}
	}
	for i, c := range ps.InitContainers {
		got := findEnv(c.Env, kmv1.EnvAgentDeployObject)
		if c.Name == kmv1.ContainerNameInitRuntime {
			assert.NotNil(t, got, "init container %d (%s) must have %s", i, c.Name, kmv1.EnvAgentDeployObject)
		} else {
			assert.Nil(t, got, "init container %d (%s) must NOT have %s", i, c.Name, kmv1.EnvAgentDeployObject)
		}
	}
}

func TestBuildPodSpec_AgentNameChangeFlowsIntoBrokerEnv(t *testing.T) {
	a := newAgentDeploy("greeter", 1)
	b := newAgentDeploy("greeter", 1)
	b.Spec.Name = "renamed"

	envA := findEnv(brokerFromSpec(t, buildPodSpec(a, testBrokerImage, "", corev1.ResourceRequirements{})).Env, kmv1.EnvAgentDeployObject)
	envB := findEnv(brokerFromSpec(t, buildPodSpec(b, testBrokerImage, "", corev1.ResourceRequirements{})).Env, kmv1.EnvAgentDeployObject)
	require.NotNil(t, envA)
	require.NotNil(t, envB)
	assert.NotEqual(t, envA.Value, envB.Value)
}

func TestBuildPodSpec_ReplicasChangeDoesNotAffectBrokerEnv(t *testing.T) {
	a := newAgentDeploy("greeter", 1)
	b := newAgentDeploy("greeter", 1)
	b.Spec.Replicas = ptr.To[int32](5)

	envA := findEnv(brokerFromSpec(t, buildPodSpec(a, testBrokerImage, "", corev1.ResourceRequirements{})).Env, kmv1.EnvAgentDeployObject)
	envB := findEnv(brokerFromSpec(t, buildPodSpec(b, testBrokerImage, "", corev1.ResourceRequirements{})).Env, kmv1.EnvAgentDeployObject)
	require.NotNil(t, envA)
	require.NotNil(t, envB)
	assert.Equal(t, envA.Value, envB.Value)
}

func TestBuildPodSpec_InjectsDownwardAPIEnv(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	check := func(t *testing.T, c corev1.Container) {
		t.Helper()
		ns := findEnv(c.Env, kmv1.EnvNamespace)
		require.NotNil(t, ns, "expected NAMESPACE env on %s", c.Name)
		require.NotNil(t, ns.ValueFrom)
		require.NotNil(t, ns.ValueFrom.FieldRef)
		assert.Equal(t, "metadata.namespace", ns.ValueFrom.FieldRef.FieldPath)

		pn := findEnv(c.Env, kmv1.EnvPodName)
		require.NotNil(t, pn, "expected POD_NAME env on %s", c.Name)
		require.NotNil(t, pn.ValueFrom)
		require.NotNil(t, pn.ValueFrom.FieldRef)
		assert.Equal(t, "metadata.name", pn.ValueFrom.FieldRef.FieldPath)
	}

	// Every container - controller-owned and user-supplied - receives the
	// downward-API common env (NAMESPACE, POD_NAME).
	for _, c := range ps.Containers {
		t.Run(c.Name, func(t *testing.T) { check(t, c) })
	}
	for _, c := range ps.InitContainers {
		t.Run("init/"+c.Name, func(t *testing.T) { check(t, c) })
	}
}

func TestBuildPodSpec_BuiltinEnvWinsOnConflict(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Container = &kmv1.Container{
		Env: []corev1.EnvVar{{Name: kmv1.EnvNamespace, Value: "user-override"}},
	}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	// Agent is the sidecar in init containers - find it by name.
	var agent corev1.Container
	for _, c := range ps.InitContainers {
		if c.Name == kmv1.ContainerNameAgent {
			agent = c
			break
		}
	}
	require.Equal(t, kmv1.ContainerNameAgent, agent.Name, "agent must be present in init containers")

	ns := findEnv(agent.Env, kmv1.EnvNamespace)
	require.NotNil(t, ns)
	assert.Empty(t, ns.Value, "user-supplied literal must be replaced by the downward-API ref")
	require.NotNil(t, ns.ValueFrom)
	require.NotNil(t, ns.ValueFrom.FieldRef)
	assert.Equal(t, "metadata.namespace", ns.ValueFrom.FieldRef.FieldPath)

	// Built-in entry replaces the user entry in place - no duplicate key.
	var nsCount int
	for _, e := range agent.Env {
		if e.Name == kmv1.EnvNamespace {
			nsCount++
		}
	}
	assert.Equal(t, 1, nsCount, "merged env must not contain duplicate NAMESPACE entries")

	pn := findEnv(agent.Env, kmv1.EnvPodName)
	require.NotNil(t, pn)
	require.NotNil(t, pn.ValueFrom)
}

func TestBuildPodSpec_AgentProjectsContainerFields(t *testing.T) {
	pullAlways := corev1.PullAlways
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Container = &kmv1.Container{
		Image:           "user/agent:v1",
		Command:         []string{"/bin/agent"},
		Args:            []string{"--foo", "bar"},
		Env:             []corev1.EnvVar{{Name: "AGENT_FLAG", Value: "on"}},
		EnvFrom:         []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "agent-cfg"}}}},
		ImagePullPolicy: &pullAlways,
		Ports:           []corev1.ContainerPort{{Name: "user", ContainerPort: 7000}},
	}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	agent := initContainerByName(ps, kmv1.ContainerNameAgent)
	require.Equal(t, kmv1.ContainerNameAgent, agent.Name)
	assert.Equal(t, "user/agent:v1", agent.Image)
	assert.Equal(t, []string{"/bin/agent"}, agent.Command)
	assert.Equal(t, []string{"--foo", "bar"}, agent.Args)
	assert.NotNil(t, findEnv(agent.Env, "AGENT_FLAG"), "user-supplied env must flow through")
	require.Len(t, agent.EnvFrom, 1)
	assert.Equal(t, "agent-cfg", agent.EnvFrom[0].ConfigMapRef.Name)
	assert.Equal(t, corev1.PullAlways, agent.ImagePullPolicy)
	require.Len(t, agent.Ports, 1)
	assert.Equal(t, "user", agent.Ports[0].Name)
	assert.Equal(t, int32(7000), agent.Ports[0].ContainerPort)
}

func TestBuildPodSpec_AgentProbes(t *testing.T) {
	wantCmd := []string{
		kmv1.ProbeBinaryPath,
		"--mode=grpc",
		"--socket=" + kmv1.BrokerGRPCSocketPath,
	}

	t.Run("defaults_when_spec_has_no_probes", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		ad.Spec.Container = &kmv1.Container{Image: "user/agent:v1"}

		agent := initContainerByName(buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}), kmv1.ContainerNameAgent)

		require.NotNil(t, agent.ReadinessProbe)
		require.NotNil(t, agent.ReadinessProbe.Exec)
		assert.Equal(t, wantCmd, agent.ReadinessProbe.Exec.Command)
		assert.Equal(t, kmv1.DefaultAgentReadinessInitialDelaySec, agent.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, kmv1.DefaultAgentReadinessPeriodSec, agent.ReadinessProbe.PeriodSeconds)
		assert.Equal(t, kmv1.DefaultAgentReadinessTimeoutSec, agent.ReadinessProbe.TimeoutSeconds)
		assert.Equal(t, kmv1.DefaultAgentReadinessFailureThreshold, agent.ReadinessProbe.FailureThreshold)
		assert.Equal(t, kmv1.DefaultAgentReadinessSuccessThreshold, agent.ReadinessProbe.SuccessThreshold)

		require.NotNil(t, agent.LivenessProbe)
		require.NotNil(t, agent.LivenessProbe.Exec)
		assert.Equal(t, wantCmd, agent.LivenessProbe.Exec.Command)
		assert.Equal(t, kmv1.DefaultAgentLivenessInitialDelaySec, agent.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, kmv1.DefaultAgentLivenessPeriodSec, agent.LivenessProbe.PeriodSeconds)
		assert.Equal(t, kmv1.DefaultAgentLivenessTimeoutSec, agent.LivenessProbe.TimeoutSeconds)
		assert.Equal(t, kmv1.DefaultAgentLivenessFailureThreshold, agent.LivenessProbe.FailureThreshold)
		assert.Equal(t, kmv1.DefaultAgentLivenessSuccessThreshold, agent.LivenessProbe.SuccessThreshold)

		require.NotNil(t, agent.StartupProbe)
		require.NotNil(t, agent.StartupProbe.Exec)
		assert.Equal(t, wantCmd, agent.StartupProbe.Exec.Command)
		assert.Equal(t, kmv1.DefaultAgentStartupInitialDelaySec, agent.StartupProbe.InitialDelaySeconds)
		assert.Equal(t, kmv1.DefaultAgentStartupPeriodSec, agent.StartupProbe.PeriodSeconds)
		assert.Equal(t, kmv1.DefaultAgentStartupTimeoutSec, agent.StartupProbe.TimeoutSeconds)
		assert.Equal(t, kmv1.DefaultAgentStartupFailureThreshold, agent.StartupProbe.FailureThreshold)
		assert.Equal(t, kmv1.DefaultAgentStartupSuccessThreshold, agent.StartupProbe.SuccessThreshold)
	})

	t.Run("honors_spec_timing_overrides_per_field", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		ad.Spec.Container = &kmv1.Container{
			Image: "user/agent:v1",
			ReadinessProbe: &kmv1.Probe{
				PeriodSeconds:    ptr.To(int32(15)),
				FailureThreshold: ptr.To(int32(7)),
			},
			LivenessProbe: &kmv1.Probe{
				InitialDelaySeconds: ptr.To(int32(45)),
				TimeoutSeconds:      ptr.To(int32(8)),
			},
			StartupProbe: &kmv1.Probe{
				PeriodSeconds:    ptr.To(int32(3)),
				FailureThreshold: ptr.To(int32(60)),
			},
		}

		agent := initContainerByName(buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}), kmv1.ContainerNameAgent)

		require.NotNil(t, agent.ReadinessProbe)
		require.NotNil(t, agent.ReadinessProbe.Exec)
		assert.Equal(t, wantCmd, agent.ReadinessProbe.Exec.Command, "exec handler stays controller-owned")
		assert.Equal(t, int32(15), agent.ReadinessProbe.PeriodSeconds, "user override wins")
		assert.Equal(t, int32(7), agent.ReadinessProbe.FailureThreshold, "user override wins")
		assert.Equal(t, int32(2), agent.ReadinessProbe.TimeoutSeconds, "unset fields fall back to default")
		assert.Equal(t, kmv1.DefaultAgentReadinessInitialDelaySec, agent.ReadinessProbe.InitialDelaySeconds, "unset fields fall back to default")
		assert.Equal(t, int32(1), agent.ReadinessProbe.SuccessThreshold, "unset fields fall back to default")

		require.NotNil(t, agent.LivenessProbe)
		require.NotNil(t, agent.LivenessProbe.Exec)
		assert.Equal(t, wantCmd, agent.LivenessProbe.Exec.Command, "exec handler stays controller-owned")
		assert.Equal(t, int32(45), agent.LivenessProbe.InitialDelaySeconds, "user override wins")
		assert.Equal(t, int32(8), agent.LivenessProbe.TimeoutSeconds, "user override wins")
		assert.Equal(t, kmv1.DefaultAgentLivenessPeriodSec, agent.LivenessProbe.PeriodSeconds, "unset fields fall back to default")
		assert.Equal(t, int32(6), agent.LivenessProbe.FailureThreshold, "unset fields fall back to default")
		assert.Equal(t, int32(1), agent.LivenessProbe.SuccessThreshold, "unset fields fall back to default")

		require.NotNil(t, agent.StartupProbe)
		require.NotNil(t, agent.StartupProbe.Exec)
		assert.Equal(t, wantCmd, agent.StartupProbe.Exec.Command, "exec handler stays controller-owned")
		assert.Equal(t, int32(3), agent.StartupProbe.PeriodSeconds, "user override wins")
		assert.Equal(t, int32(60), agent.StartupProbe.FailureThreshold, "user override wins")
		assert.Equal(t, kmv1.DefaultAgentStartupInitialDelaySec, agent.StartupProbe.InitialDelaySeconds, "unset fields fall back to default")
		assert.Equal(t, kmv1.DefaultAgentStartupTimeoutSec, agent.StartupProbe.TimeoutSeconds, "unset fields fall back to default")
		assert.Equal(t, int32(1), agent.StartupProbe.SuccessThreshold, "unset fields fall back to default")
	})
}

func initContainerByName(ps corev1.PodSpec, name string) corev1.Container {
	for _, c := range ps.InitContainers {
		if c.Name == name {
			return c
		}
	}
	return corev1.Container{}
}

func TestBuildPodSpec_BrokerProbes(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Container = &kmv1.Container{Image: "user/agent:v1"}

	broker := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}).Containers[0]
	require.Equal(t, kmv1.ContainerNameAgentBroker, broker.Name)

	require.NotNil(t, broker.ReadinessProbe)
	require.NotNil(t, broker.ReadinessProbe.HTTPGet, "readiness hits the broker's own /readyz over HTTPS")
	assert.Equal(t, "/readyz", broker.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, "introspect", broker.ReadinessProbe.HTTPGet.Port.String())
	assert.Equal(t, corev1.URISchemeHTTPS, broker.ReadinessProbe.HTTPGet.Scheme)
	assert.Equal(t, kmv1.DefaultBrokerReadinessInitialDelaySec, broker.ReadinessProbe.InitialDelaySeconds)
	assert.Equal(t, kmv1.DefaultBrokerReadinessPeriodSec, broker.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, kmv1.DefaultBrokerReadinessTimeoutSec, broker.ReadinessProbe.TimeoutSeconds)
	assert.Equal(t, kmv1.DefaultBrokerReadinessFailureThreshold, broker.ReadinessProbe.FailureThreshold)
	assert.Equal(t, kmv1.DefaultBrokerReadinessSuccessThreshold, broker.ReadinessProbe.SuccessThreshold)

	require.NotNil(t, broker.LivenessProbe)
	require.NotNil(t, broker.LivenessProbe.HTTPGet)
	assert.Equal(t, "/healthz", broker.LivenessProbe.HTTPGet.Path)
	assert.Equal(t, "introspect", broker.LivenessProbe.HTTPGet.Port.String())
	assert.Equal(t, corev1.URISchemeHTTPS, broker.LivenessProbe.HTTPGet.Scheme)
	assert.Equal(t, kmv1.DefaultBrokerLivenessInitialDelaySec, broker.LivenessProbe.InitialDelaySeconds)
	assert.Equal(t, kmv1.DefaultBrokerLivenessPeriodSec, broker.LivenessProbe.PeriodSeconds)
	assert.Equal(t, kmv1.DefaultBrokerLivenessTimeoutSec, broker.LivenessProbe.TimeoutSeconds)
	assert.Equal(t, kmv1.DefaultBrokerLivenessFailureThreshold, broker.LivenessProbe.FailureThreshold)
	assert.Equal(t, kmv1.DefaultBrokerLivenessSuccessThreshold, broker.LivenessProbe.SuccessThreshold)
}

func TestBuildPodSpec_BrokerContainerPreservesProbes(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Container = &kmv1.Container{Image: "user/agent:v1"}
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{ImagePullPolicy: corev1.PullIfNotPresent}

	broker := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}).Containers[0]

	require.NotNil(t, broker.ReadinessProbe, "BrokerContainer must not clobber controller-owned probes")
	require.NotNil(t, broker.ReadinessProbe.HTTPGet)
	require.NotNil(t, broker.LivenessProbe)
	require.NotNil(t, broker.LivenessProbe.HTTPGet)
}

func TestBuildPodSpec_InitContainerTemplateApplied(t *testing.T) {
	// InitContainer is the user's knob for tuning the controller-owned
	// init-runtime container - resources, env, securityContext, etc. -
	// without being able to override its identity (name, image, args).
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.InitContainer = &kmv1.ContainerTemplate{
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             []corev1.EnvVar{{Name: "INIT_DEBUG", Value: "1"}},
	}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
	initRuntime := initContainerByName(ps, kmv1.ContainerNameInitRuntime)

	assert.Equal(t, corev1.PullIfNotPresent, initRuntime.ImagePullPolicy)
	assert.NotNil(t, findEnv(initRuntime.Env, "INIT_DEBUG"), "InitContainer.Env must be applied to init-runtime")

	// Infrastructure identity is untouched.
	assert.Equal(t, kmv1.ContainerNameInitRuntime, initRuntime.Name)
	assert.Equal(t, testBrokerImage, initRuntime.Image)
	assert.Equal(t, []string{"init-runtime"}, initRuntime.Args)
	assert.NotNil(t, findEnv(initRuntime.Env, kmv1.EnvAgentDeployObject),
		"controller-stamped env must survive template application")
}

func TestBuildPodSpec_InitContainerTemplateResourcesWinOverDefaults(t *testing.T) {
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")},
	}
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.InitContainer = &kmv1.ContainerTemplate{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"cpu": resource.MustParse("500m")},
		},
	}

	initRuntime := initContainerByName(buildPodSpec(ad, testBrokerImage, "", defaults), kmv1.ContainerNameInitRuntime)
	assert.Equal(t, resource.MustParse("500m"), initRuntime.Resources.Requests["cpu"], "explicit InitContainer.resources must win over the controller default")
}

func TestBuildPodSpec_BrokerPreStopDrain(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	broker := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}).Containers[0]

	require.NotNil(t, broker.Lifecycle, "broker needs a preStop drain hook")
	require.NotNil(t, broker.Lifecycle.PreStop)
	require.NotNil(t, broker.Lifecycle.PreStop.Exec)
	assert.Equal(t, []string{kmv1.KynomeshBinaryPath, "drain"}, broker.Lifecycle.PreStop.Exec.Command)
}

func TestBuildPodSpec_TerminationGracePeriod(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
		require.NotNil(t, ps.TerminationGracePeriodSeconds, "grace period must be defaulted for agentic drains")
		assert.Equal(t, kmv1.DefaultTerminationGracePeriodSeconds, *ps.TerminationGracePeriodSeconds)
	})

	t.Run("user override preserved", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		custom := int64(300)
		ad.Spec.TerminationGracePeriodSeconds = &custom
		ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
		require.NotNil(t, ps.TerminationGracePeriodSeconds)
		assert.Equal(t, custom, *ps.TerminationGracePeriodSeconds, "a user-set grace period must win over the default")
	})
}

func TestBuildPodSpec_BrokerGraceEnvInjected(t *testing.T) {
	brokerGraceEnv := func(ad *kmv1.AgentDeploy) string {
		broker := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{}).Containers[0]
		for _, e := range broker.Env {
			if e.Name == kmv1.EnvTerminationGraceSeconds {
				return e.Value
			}
		}
		return ""
	}

	t.Run("default", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		assert.Equal(t, "120", brokerGraceEnv(ad), "broker env carries the resolved grace period")
	})

	t.Run("user override", func(t *testing.T) {
		ad := newAgentDeploy("greeter", 1)
		custom := int64(300)
		ad.Spec.TerminationGracePeriodSeconds = &custom
		assert.Equal(t, "300", brokerGraceEnv(ad))
	})
}

func TestBuildPodSpec_BrokerContainerAppliedAfterDefaults(t *testing.T) {
	// BrokerContainer is the user's knob for tuning the controller-owned
	// broker container - resources, env, securityContext, etc. - without
	// being able to override the broker's identity (name, image, args).
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             []corev1.EnvVar{{Name: "BROKER_DEBUG", Value: "1"}},
	}

	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})
	broker := brokerFromSpec(t, ps)

	// User-supplied tuning was applied...
	assert.Equal(t, corev1.PullIfNotPresent, broker.ImagePullPolicy)
	assert.NotNil(t, findEnv(broker.Env, "BROKER_DEBUG"), "BrokerContainer.Env must be appended to the broker")

	// ...but the broker's infrastructure identity is untouched.
	assert.Equal(t, kmv1.ContainerNameAgentBroker, broker.Name)
	assert.Equal(t, testBrokerImage, broker.Image)
	assert.Equal(t, []string{"broker"}, broker.Args)
	assert.NotNil(t, findEnv(broker.Env, kmv1.EnvAgentDeployObject),
		"controller-stamped env must survive template application")
}

func findEnv(env []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}

func TestBuildPodSpec_StampsBrokerPullPolicyOnControllerOwnedContainers(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "user-init", Image: "busybox"}}

	ps := buildPodSpec(ad, testBrokerImage, corev1.PullAlways, corev1.ResourceRequirements{})

	broker := brokerFromSpec(t, ps)
	assert.Equal(t, corev1.PullAlways, broker.ImagePullPolicy, "broker must carry the configured pull policy")

	initRuntime := initContainerByName(ps, kmv1.ContainerNameInitRuntime)
	assert.Equal(t, corev1.PullAlways, initRuntime.ImagePullPolicy, "init-runtime must carry the configured pull policy")

	for _, c := range ps.Containers {
		if c.Name == kmv1.ContainerNameAgentBroker {
			continue
		}
		assert.Empty(t, c.ImagePullPolicy, "user sidecar %s must not receive the broker pull policy", c.Name)
	}
	for _, c := range ps.InitContainers {
		if c.Name == kmv1.ContainerNameInitRuntime || c.Name == kmv1.ContainerNameAgent {
			continue
		}
		assert.Empty(t, c.ImagePullPolicy, "user init container %s must not receive the broker pull policy", c.Name)
	}
}

func TestBuildPodSpec_DefaultResourcesAppliedToControllerOwnedContainersOnly(t *testing.T) {
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("128Mi")},
	}
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.Sidecars = []corev1.Container{{Name: "user-sidecar", Image: "busybox"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "user-init", Image: "busybox"}}

	ps := buildPodSpec(ad, testBrokerImage, "", defaults)

	broker := brokerFromSpec(t, ps)
	assert.Equal(t, defaults.Requests, broker.Resources.Requests, "broker must receive the default resources when unset")

	initRuntime := initContainerByName(ps, kmv1.ContainerNameInitRuntime)
	assert.Equal(t, defaults.Requests, initRuntime.Resources.Requests, "init-runtime must receive the default resources when unset")

	sidecar := ps.Containers[1]
	require.Equal(t, "user-sidecar", sidecar.Name)
	assert.Empty(t, sidecar.Resources.Requests, "user sidecars must not receive the controller's default resources")

	userInit := ps.InitContainers[1]
	require.Equal(t, "user-init", userInit.Name)
	assert.Empty(t, userInit.Resources.Requests, "user init containers must not receive the controller's default resources")
}

func TestBuildPodSpec_ExplicitBrokerResourcesWinOverDefaults(t *testing.T) {
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")},
	}
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"cpu": resource.MustParse("500m")},
		},
	}

	broker := buildPodSpec(ad, testBrokerImage, "", defaults).Containers[0]
	assert.Equal(t, resource.MustParse("500m"), broker.Resources.Requests["cpu"], "explicit brokerContainer.resources must win over the controller default")
}

func TestBuildPodSpec_BrokerContainerResourcesNotMergedWithDefaults(t *testing.T) {
	// The controller default sets a cpu request; brokerContainer only sets a
	// memory limit. All-or-nothing means the default's cpu request must NOT
	// be merged in alongside the user's memory limit.
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")},
		Limits:   corev1.ResourceList{"memory": resource.MustParse("100Mi")},
	}
	ad := newAgentDeploy("greeter", 1)
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"memory": resource.MustParse("200Mi")},
		},
	}

	broker := buildPodSpec(ad, testBrokerImage, "", defaults).Containers[0]
	assert.Equal(t, resource.MustParse("200Mi"), broker.Resources.Limits["memory"], "user-set limit must be preserved")
	assert.Empty(t, broker.Resources.Requests, "default requests must not be merged in when the container already set any resource")
}

func TestBuildPodSpec_EmptyBrokerPullPolicyLeavesFieldUnset(t *testing.T) {
	ad := newAgentDeploy("greeter", 1)
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	broker := brokerFromSpec(t, ps)
	assert.Empty(t, broker.ImagePullPolicy, "empty pull policy must leave kubelet default in effect")

	initRuntime := initContainerByName(ps, kmv1.ContainerNameInitRuntime)
	assert.Empty(t, initRuntime.ImagePullPolicy, "empty pull policy must leave kubelet default in effect")
}

func TestBuildPodSpec_DefaultServiceNames(t *testing.T) {
	ad := newAgentDeploy("hello-a1", 1)
	ad.Spec.Container = &kmv1.Container{Image: "agent:latest"}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	agent := initContainerByName(ps, kmv1.ContainerNameAgent)
	got := findEnv(agent.Env, "OTEL_SERVICE_NAME")
	require.NotNil(t, got)
	assert.Equal(t, "hello-a1", got.Value)

	got = findEnv(brokerFromSpec(t, ps).Env, "OTEL_SERVICE_NAME")
	require.NotNil(t, got)
	assert.Equal(t, "hello-a1-broker", got.Value)
}

func TestBuildPodSpec_ServiceNameOnlyOnAgentAndBroker(t *testing.T) {
	ad := newAgentDeploy("hello-a1", 1)
	ad.Spec.Container = &kmv1.Container{Image: "agent:latest"}
	ad.Spec.Sidecars = []corev1.Container{{Name: "side", Image: "side:latest"}}
	ad.Spec.InitContainers = []corev1.Container{{Name: "prep", Image: "prep:latest"}}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	for _, c := range append(append([]corev1.Container{}, ps.Containers...), ps.InitContainers...) {
		switch c.Name {
		case kmv1.ContainerNameAgent, kmv1.ContainerNameAgentBroker:
		default:
			assert.Nil(t, findEnv(c.Env, "OTEL_SERVICE_NAME"), "container %s", c.Name)
		}
	}
}

func TestBuildPodSpec_UserServiceNameWins(t *testing.T) {
	ad := newAgentDeploy("hello-a1", 1)
	ad.Spec.Container = &kmv1.Container{
		Image: "agent:latest",
		Env:   []corev1.EnvVar{{Name: "OTEL_SERVICE_NAME", Value: "my-agent"}},
	}
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{
		Env: []corev1.EnvVar{{Name: "OTEL_SERVICE_NAME", Value: "my-broker"}},
	}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	agent := initContainerByName(ps, kmv1.ContainerNameAgent)
	assert.Equal(t, []corev1.EnvVar{{Name: "OTEL_SERVICE_NAME", Value: "my-agent"}}, agent.Env[:1])
	var count int
	for _, e := range agent.Env {
		if e.Name == "OTEL_SERVICE_NAME" {
			count++
		}
	}
	assert.Equal(t, 1, count, "no duplicate OTEL_SERVICE_NAME on the agent")

	got := findEnv(brokerFromSpec(t, ps).Env, "OTEL_SERVICE_NAME")
	require.NotNil(t, got)
	assert.Equal(t, "my-broker", got.Value)
}

func TestBuildPodSpec_ServiceNameFromResourceAttributesWins(t *testing.T) {
	// OTEL_SERVICE_NAME would override service.name in OTEL_RESOURCE_ATTRIBUTES.
	ad := newAgentDeploy("hello-a1", 1)
	ad.Spec.Container = &kmv1.Container{
		Image: "agent:latest",
		Env:   []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "team=x,service.name=my-agent"}},
	}
	ad.Spec.BrokerContainer = &kmv1.ContainerTemplate{
		Env: []corev1.EnvVar{{Name: "OTEL_RESOURCE_ATTRIBUTES", Value: "service.name=my-broker"}},
	}
	ps := buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	assert.Nil(t, findEnv(initContainerByName(ps, kmv1.ContainerNameAgent).Env, "OTEL_SERVICE_NAME"))
	assert.Nil(t, findEnv(brokerFromSpec(t, ps).Env, "OTEL_SERVICE_NAME"))
}

func TestBuildPodSpec_ServiceNameDoesNotMutateSpecEnv(t *testing.T) {
	env := make([]corev1.EnvVar, 1, 4)
	env[0] = corev1.EnvVar{Name: "FOO", Value: "bar"}
	ad := newAgentDeploy("hello-a1", 1)
	ad.Spec.Container = &kmv1.Container{Image: "agent:latest", Env: env}

	buildPodSpec(ad, testBrokerImage, "", corev1.ResourceRequirements{})

	assert.Equal(t, []corev1.EnvVar{{Name: "FOO", Value: "bar"}}, ad.Spec.Container.Env)
	assert.Equal(t, corev1.EnvVar{}, env[:2][1], "backing array must stay untouched")
}
