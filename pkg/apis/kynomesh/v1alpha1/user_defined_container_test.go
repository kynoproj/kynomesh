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

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func TestContainer_ApplyDefaultsFrom(t *testing.T) {
	t.Run("nil template is a no-op", func(t *testing.T) {
		c := &Container{Image: "agent", ImagePullPolicy: ptr.To(corev1.PullNever)}
		c.ApplyDefaultsFrom(nil)
		assert.Equal(t, corev1.PullNever, *c.ImagePullPolicy)
	})

	t.Run("fills unset fields from the template", func(t *testing.T) {
		c := &Container{Image: "agent"}
		c.ApplyDefaultsFrom(&ContainerTemplate{
			ImagePullPolicy: corev1.PullAlways,
			SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](1000)},
			Env:             []corev1.EnvVar{{Name: "FOO", Value: "tmpl"}},
			EnvFrom:         []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}}},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("500Mi")},
				Claims: []corev1.ResourceClaim{{Name: "gpu"}},
			},
		})
		assert.Equal(t, "agent", c.Image)
		assert.Equal(t, corev1.PullAlways, *c.ImagePullPolicy)
		assert.NotNil(t, c.SecurityContext)
		assert.Equal(t, []corev1.EnvVar{{Name: "FOO", Value: "tmpl"}}, c.Env)
		assert.Len(t, c.EnvFrom, 1)
		assert.Equal(t, "500Mi", c.Resources.Limits.Memory().String())
		assert.Equal(t, []corev1.ResourceClaim{{Name: "gpu"}}, c.Resources.Claims)
	})

	t.Run("own values win, env and resources merge", func(t *testing.T) {
		c := &Container{
			ImagePullPolicy: ptr.To(corev1.PullNever),
			Env:             []corev1.EnvVar{{Name: "FOO", Value: "own"}},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			},
		}
		c.ApplyDefaultsFrom(&ContainerTemplate{
			ImagePullPolicy: corev1.PullAlways,
			Env:             []corev1.EnvVar{{Name: "FOO", Value: "tmpl"}, {Name: "BAR", Value: "tmpl"}},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("500Mi"),
				},
			},
		})

		assert.Equal(t, corev1.PullNever, *c.ImagePullPolicy)
		assert.Equal(t, []corev1.EnvVar{{Name: "FOO", Value: "own"}, {Name: "BAR", Value: "tmpl"}}, c.Env)
		assert.Equal(t, "2", c.Resources.Limits.Cpu().String())
		assert.Equal(t, "500Mi", c.Resources.Limits.Memory().String())
	})

	t.Run("empty template pull policy leaves the field nil", func(t *testing.T) {
		c := &Container{}
		c.ApplyDefaultsFrom(&ContainerTemplate{})
		assert.Nil(t, c.ImagePullPolicy)
	})
}
