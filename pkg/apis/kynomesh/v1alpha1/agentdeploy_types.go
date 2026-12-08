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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:validation:Enum="";Running;Paused;Failed
type AgentDeployPhase string

const (
	AgentDeployPhaseUnknown AgentDeployPhase = ""
	AgentDeployPhaseRunning AgentDeployPhase = "Running"
	AgentDeployPhaseFailed  AgentDeployPhase = "Failed"

	// AgentDeployConditionDeployed has the status True when the AgentDeploy related sub resources are deployed.
	AgentDeployConditionDeployed ConditionType = "Deployed"
	// AgentDeployConditionPodsHealthy has the status True when all the AgentDeploy pods are healthy.
	AgentDeployConditionPodsHealthy ConditionType = "PodsHealthy"
)

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=ad
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Desired",type=string,JSONPath=`.status.desiredReplicas`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.replicas`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Reason",priority=8,type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Message",priority=8,type=string,JSONPath=`.status.message`
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:openapi-gen=true
type AgentDeploy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec AgentDeploySpec `json:"spec" protobuf:"bytes,2,opt,name=spec"`
	// +optional
	Status AgentDeployStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

type AgentDeploySpec struct {
	AbstractAgentDeploy `json:",inline" protobuf:"bytes,1,opt,name=abstractAgentDeploy"`
	// AgentSetName is the name of the AgentSet that owns this AgentDeploy.
	// +kubebuilder:validation:Required
	AgentSetName string `json:"agentSetName" protobuf:"bytes,2,opt,name=agentSetName"`
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty" protobuf:"varint,3,opt,name=replicas"`
	// Topology is stamped by the AgentSet controller and tells this agent
	// which peers it should discover.
	// +optional
	Topology Topology `json:"topology,omitempty" protobuf:"bytes,4,opt,name=topology"`
}

// Topology captures the information an agent needs to know about: the routing
// pattern, whether it is the entry agent, and the set of peers it is allowed
// to discover.
type Topology struct {
	// Pattern is the AgentSet's routing pattern.
	// +optional
	Pattern AgentPattern `json:"pattern,omitempty" protobuf:"bytes,1,opt,name=pattern,casttype=AgentPattern"`
	// IsEntry is true if this agent is the AgentSet's entry agent.
	// +optional
	IsEntry bool `json:"isEntry,omitempty" protobuf:"varint,2,opt,name=isEntry"`
	// Peers lists the agents this agent is allowed to discover, derived
	// from Pattern. Names are short agent names.
	// +optional
	Peers []Peer `json:"peers,omitempty" protobuf:"bytes,3,rep,name=peers"`
}

// Peer is a single discoverable agent reference.
type Peer struct {
	// Name is the short agent name.
	// +kubebuilder:validation:Required
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`
	// Kind tells the broker how to reach this peer.
	// +kubebuilder:validation:Enum=Managed;External
	// +kubebuilder:default=Managed
	// +optional
	Kind PeerKind `json:"kind,omitempty" protobuf:"bytes,2,opt,name=kind,casttype=PeerKind"`
	// URL is the full URL of the peer's broker. For Managed peers it is
	// populated by the init container from cluster DNS; for External
	// peers it must be supplied by the user.
	// +optional
	URL string `json:"url,omitempty" protobuf:"bytes,3,opt,name=url"`
}

// PeerKind is how the broker should treat a peer entry.
// +kubebuilder:validation:Enum=Managed;External
type PeerKind string

const (
	// PeerKindManaged is a peer that is another AgentDeploy in the same
	// AgentSet, reachable via the AgentSet's headless service naming.
	PeerKindManaged PeerKind = "Managed"
	// PeerKindExternal is a peer outside the AgentSet, reachable at an
	// explicit address.
	PeerKindExternal PeerKind = "External"
)

type AbstractAgentDeploy struct {
	// +kubebuilder:validation:Required
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`
	// +optional
	AbstractPodTemplate `json:",inline" protobuf:"bytes,2,opt,name=abstractPodTemplate"`
	// Agent container, the user's agent code runs here.
	// +kubebuilder:validation:Required
	Container *Container `json:"container" protobuf:"bytes,3,opt,name=container"`
	// Container template for the init container.
	// +optional
	InitContainer *ContainerTemplate `json:"initContainer,omitempty" protobuf:"bytes,4,opt,name=initContainer"`
	// Container template for the broker container.
	// +optional
	BrokerContainer *ContainerTemplate `json:"brokerContainer,omitempty" protobuf:"bytes,5,opt,name=brokerContainer"`
	// +optional
	// +patchStrategy=merge
	// +patchMergeKey=name
	Volumes []corev1.Volume `json:"volumes,omitempty" patchStrategy:"merge" patchMergeKey:"name" protobuf:"bytes,6,rep,name=volumes"`
	// Settings for autoscaling
	// +optional
	Scale Scale `json:"scale,omitempty" protobuf:"bytes,7,opt,name=scale"`
	// RateLimit configures broker-side admission control. When unset, the
	// broker admits requests without limit.
	// +optional
	RateLimit *RateLimit `json:"rateLimit,omitempty" protobuf:"bytes,8,opt,name=rateLimit"`
	// List of customized init containers belonging to the pod.
	// More info: https://kubernetes.io/docs/concepts/workloads/pods/init-containers/
	// +optional
	InitContainers []corev1.Container `json:"initContainers,omitempty" protobuf:"bytes,9,rep,name=initContainers"`
	// List of customized sidecar containers belonging to the pod.
	// +optional
	Sidecars []corev1.Container `json:"sidecars,omitempty" protobuf:"bytes,10,rep,name=sidecars"`
	// The strategy to use to replace existing pods with new ones.
	// +kubebuilder:default={"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": "25%"}}
	// +optional
	UpdateStrategy UpdateStrategy `json:"updateStrategy,omitempty" protobuf:"bytes,11,opt,name=updateStrategy"`
	// PublicBaseURL is the externally reachable base URL of this agent's
	// broker (e.g. https://agent.example.com). When set, the broker uses
	// it to rewrite AgentCard SupportedInterfaces URLs so external clients
	// can reach the agent through an ingress or gateway in front of the
	// cluster. If empty, the broker advertises its in-cluster address.
	// +optional
	PublicBaseURL string `json:"publicBaseURL,omitempty" protobuf:"bytes,12,opt,name=publicBaseURL"`
	// DriftReload controls automatic reload-on-drift for this agent. When
	// unset, it inherits the AgentSet-level default (spec.driftReload).
	// +optional
	DriftReload *DriftReload `json:"driftReload,omitempty" protobuf:"bytes,13,opt,name=driftReload"`
}

type AgentDeployStatus struct {
	Status `json:",inline" protobuf:"bytes,1,opt,name=status"`
	// +optional
	Phase AgentDeployPhase `json:"phase" protobuf:"bytes,2,opt,name=phase,casttype=AgentDeployPhase"`
	// Total number of non-terminated pods targeted by this AgentDeploy (their labels match the selector).
	// +optional
	Replicas uint32 `json:"replicas" protobuf:"varint,3,opt,name=replicas"`
	// The number of desired replicas.
	// +optional
	DesiredReplicas uint32 `json:"desiredReplicas" protobuf:"varint,4,opt,name=desiredReplicas"`
	// +optional
	Selector string `json:"selector,omitempty" protobuf:"bytes,5,opt,name=selector"`
	// +optional
	Reason string `json:"reason,omitempty" protobuf:"bytes,6,opt,name=reason"`
	// +optional
	Message string `json:"message,omitempty" protobuf:"bytes,7,opt,name=message"`
	// Time of last scaling operation.
	// +optional
	LastScaledAt metav1.Time `json:"lastScaledAt,omitempty" protobuf:"bytes,8,opt,name=lastScaledAt"`
	// The generation observed by the AgentDeploy controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,9,opt,name=observedGeneration"`
	// The number of pods targeted by this AgentDeploy with a Ready Condition.
	// +optional
	ReadyReplicas uint32 `json:"readyReplicas,omitempty" protobuf:"varint,10,opt,name=readyReplicas"`
	// The number of Pods created by the controller from the AgentDeploy version indicated by updateHash.
	UpdatedReplicas uint32 `json:"updatedReplicas,omitempty" protobuf:"varint,11,opt,name=updatedReplicas"`
	// The number of ready Pods created by the controller from the AgentDeploy version indicated by updateHash.
	UpdatedReadyReplicas uint32 `json:"updatedReadyReplicas,omitempty" protobuf:"varint,12,opt,name=updatedReadyReplicas"`
	// If not empty, indicates the current version of the AgentDeploy used to generate Pods.
	CurrentHash string `json:"currentHash,omitempty" protobuf:"bytes,13,opt,name=currentHash"`
	// If not empty, indicates the updated version of the AgentDeploy used to generate Pods.
	UpdateHash string `json:"updateHash,omitempty" protobuf:"bytes,14,opt,name=updateHash"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type AgentDeployList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`
	Items           []AgentDeploy `json:"items" protobuf:"bytes,2,rep,name=items"`
}

// HeadlessServiceName returns the name of the headless Service for each
// AgentDeploy.
func (ad *AgentDeploy) HeadlessServiceName() string {
	return ad.Name + "-headless"
}

// ServiceName returns the name of the normal Service for each Agent Deploy
func (ad *AgentDeploy) ServiceName() string {
	return ad.Name
}

// SimpleCopy returns a slimmed-down copy of the AgentDeploy suitable for
// embedding into a downstream consumer.
func (ad *AgentDeploy) SimpleCopy() AgentDeploy {
	out := AgentDeploy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ad.Namespace,
			Name:      ad.Name,
		},
		Spec: *ad.Spec.DeepCopy(),
	}
	out.Spec.Scale = Scale{}
	out.Spec.DriftReload = nil
	out.Spec.Replicas = nil
	out.Spec.Sidecars = nil
	out.Spec.InitContainers = nil
	out.Spec.Volumes = nil
	out.Spec.UpdateStrategy = UpdateStrategy{}
	return out
}

type AgentDeployTemplate struct {
	// +optional
	AbstractPodTemplate `json:",inline" protobuf:"bytes,1,opt,name=abstractPodTemplate"`
	// Template for the AgentDeploy init container
	// +optional
	InitContainer *ContainerTemplate `json:"initContainer,omitempty" protobuf:"bytes,2,opt,name=initContainer"`
	// Template for the AgentDeploy broker container
	// +optional
	BrokerContainer *ContainerTemplate `json:"brokerContainer,omitempty" protobuf:"bytes,3,opt,name=brokerContainer"`
	// Template for the agent container of every agent. Values set on an
	// agent's own container win.
	// +optional
	AgentContainer *ContainerTemplate `json:"agentContainer,omitempty" protobuf:"bytes,4,opt,name=agentContainer"`
}
