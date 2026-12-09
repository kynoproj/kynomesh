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

package v1alpha1

import corev1 "k8s.io/api/core/v1"

// Container is used to define the container properties for user agent.
type Container struct {
	// +optional
	Image string `json:"image" protobuf:"bytes,1,opt,name=image"`
	// +optional
	Command []string `json:"command,omitempty" protobuf:"bytes,2,rep,name=command"`
	// +optional
	Args []string `json:"args,omitempty" protobuf:"bytes,3,rep,name=args"`
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty" protobuf:"bytes,4,rep,name=env"`
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty" protobuf:"bytes,5,rep,name=envFrom"`
	// +optional
	VolumeMounts []corev1.VolumeMount `json:"volumeMounts,omitempty" protobuf:"bytes,6,rep,name=volumeMounts"`
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty" protobuf:"bytes,7,opt,name=resources"`
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty" protobuf:"bytes,8,opt,name=securityContext"`
	// +optional
	ImagePullPolicy *corev1.PullPolicy `json:"imagePullPolicy,omitempty" protobuf:"bytes,9,opt,name=imagePullPolicy,casttype=PullPolicy"`
	// +optional
	ReadinessProbe *Probe `json:"readinessProbe,omitempty" protobuf:"bytes,10,opt,name=readinessProbe"`
	// +optional
	LivenessProbe *Probe `json:"livenessProbe,omitempty" protobuf:"bytes,11,opt,name=livenessProbe"`
	// +optional
	StartupProbe *Probe `json:"startupProbe,omitempty" protobuf:"bytes,12,opt,name=startupProbe"`
	// +optional
	// +patchMergeKey=containerPort
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=containerPort
	// +listMapKey=protocol
	Ports []corev1.ContainerPort `json:"ports,omitempty" patchStrategy:"merge" patchMergeKey:"containerPort" protobuf:"bytes,13,rep,name=ports"`
}

// ApplyDefaultsFrom fills the receiver's unset fields from the template, so the
// template acts as defaults that the container's own values override
// (fill-if-unset), field by field.
func (c *Container) ApplyDefaultsFrom(tmpl *ContainerTemplate) {
	if tmpl == nil {
		return
	}
	c.Resources.Requests = mergeResourceDefaults(c.Resources.Requests, tmpl.Resources.Requests)
	c.Resources.Limits = mergeResourceDefaults(c.Resources.Limits, tmpl.Resources.Limits)
	c.Resources.Claims = mergeResourceClaims(c.Resources.Claims, tmpl.Resources.Claims)
	if c.ImagePullPolicy == nil && tmpl.ImagePullPolicy != "" {
		policy := tmpl.ImagePullPolicy
		c.ImagePullPolicy = &policy
	}
	if c.SecurityContext == nil {
		c.SecurityContext = tmpl.SecurityContext
	}
	c.Env = mergeEnvDefaults(c.Env, tmpl.Env)
	if len(c.EnvFrom) == 0 {
		c.EnvFrom = tmpl.EnvFrom
	}
}
