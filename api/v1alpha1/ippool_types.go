/*
Copyright 2019 The Kubernetes Authors.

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// IPPoolFinalizer allows IPPoolReconciler to clean up resources
	// associated with IPPool before removing it from the apiserver.
	IPPoolFinalizer = "ippool.ipam.metal3.io"
)

// AllocationStrategy defines the strategy for IP address allocation from a pool.
type AllocationStrategy string

const (
	// AllocationStrategySequential allocates IPs sequentially from pools (default).
	AllocationStrategySequential AllocationStrategy = "sequential"
	// AllocationStrategyRandom allocates IPs randomly from available pool addresses.
	AllocationStrategyRandom AllocationStrategy = "random"
)

// MetaDataIPAddress contains the info to render th ip address. It is IP-version
// agnostic.
type Pool struct {

	// Start is the first ip address that can be rendered
	Start *IPAddressStr `json:"start,omitempty"`

	// End is the last IP address that can be rendered. It is used as a validation
	// that the rendered IP is in bound.
	End *IPAddressStr `json:"end,omitempty"`

	// Subnet is used to validate that the rendered IP is in bounds. In case the
	// Start value is not given, it is derived from the subnet ip incremented by 1
	// (`192.168.0.1` for `192.168.0.0/24`)
	Subnet *IPSubnetStr `json:"subnet,omitempty"`

	// +kubebuilder:validation:Maximum=128
	// Prefix is the mask of the network as integer (max 128)
	Prefix int `json:"prefix,omitempty"`

	// Gateway is the gateway ip address
	Gateway *IPAddressStr `json:"gateway,omitempty"`

	// DNSServers is the list of dns servers
	DNSServers []IPAddressStr `json:"dnsServers,omitempty"`
}

// IPPoolSpec defines the desired state of IPPool.
type IPPoolSpec struct {

	// ClusterName is the name of the Cluster this object belongs to.
	ClusterName *string `json:"clusterName,omitempty"`

	// Pools contains the list of IP addresses pools
	Pools []Pool `json:"pools,omitempty"`

	// +kubebuilder:default=sequential
	// +kubebuilder:validation:Enum=sequential;random
	// AllocationStrategy defines how IP addresses are allocated from the pools.
	// "sequential" (default) allocates the first available IP.
	// "random" allocates a random available IP.
	// In both strategies, multiple pools are consumed in declaration order: a
	// pool is fully exhausted before the next one is used, and the strategy only
	// changes how an address is selected within a single pool.
	AllocationStrategy AllocationStrategy `json:"allocationStrategy,omitempty"`

	// PreAllocations contains the preallocated IP addresses
	PreAllocations map[string]IPAddressStr `json:"preAllocations,omitempty"`

	// +kubebuilder:validation:Maximum=128
	// Prefix is the mask of the network as integer (max 128)
	Prefix int `json:"prefix,omitempty"`

	// Gateway is the gateway ip address
	Gateway *IPAddressStr `json:"gateway,omitempty"`

	// DNSServers is the list of dns servers
	DNSServers []IPAddressStr `json:"dnsServers,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// namePrefix is the prefix used to generate the IPAddress object names
	NamePrefix string `json:"namePrefix"`
}

// IPPoolStatus defines the observed state of IPPool.
type IPPoolStatus struct {
	// LastUpdated identifies when this status was last observed.
	// +optional
	LastUpdated *metav1.Time `json:"lastUpdated,omitempty"`

	// Allocations contains the map of objects and IP addresses they have
	Allocations map[string]IPAddressStr `json:"indexes,omitempty"`

	// Capacity is the total number of IP addresses that all the pools defined
	// in the spec can hold. If the combined size of the pools is too large to
	// represent as an int64 (for example a very large IPv6 subnet such as a
	// /64 or larger), Capacity is reported as the int64 maximum and
	// CapacityCapped is set to true. If the pools cannot be sized at all,
	// Capacity is omitted.
	// +optional
	Capacity *int64 `json:"capacity,omitempty"`

	// AvailableIPCount is the number of IP addresses in the pools that are not
	// currently in use, i.e. Capacity minus the addresses already allocated.
	// It is omitted when the capacity is unknown or too large to count exactly
	// (see Capacity and CapacityCapped).
	// +optional
	AvailableIPCount *int64 `json:"availableIPCount,omitempty"`

	// CapacityCapped is true when the combined size of the pools is too large
	// to represent exactly. In that case Capacity is capped at the int64
	// maximum and AvailableIPCount is omitted. It is false during normal
	// operation, including when the pool is fully allocated.
	// +optional
	CapacityCapped bool `json:"capacityCapped,omitempty"`
	// Reservations is a reverse index of Allocations, keyed by IP address
	// instead of claim name. A claim reserves its IP here, through a
	// conflict-checked status update, before the IPAddress object for it is
	// created. This stops a claim of the other kind (metal3 vs CAPI) from
	// reserving the same IP, even when the informer cache has not yet
	// observed the first claim's IPAddress object.
	Reservations map[IPAddressStr]string `json:"reservations,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:resource:path=ippools,scope=Namespaced,categories=cluster-api,shortName=ipp;ippool;m3ipp;m3ippool;m3ippools;metal3ipp;metal3ippool;metal3ippools
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=".metadata.labels.cluster\\.x-k8s\\.io/cluster-name",description="Cluster to which this template belongs"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of Metal3IPPool"
// +kubebuilder:printcolumn:name="Capacity",type="integer",JSONPath=".status.capacity",description="Total allocatable IPs in the pool"
// +kubebuilder:printcolumn:name="Available IPs",type="integer",JSONPath=".status.availableIPCount",description="Unallocated IPs in the pool"
// +kubebuilder:printcolumn:name="Capacity Capped",type="boolean",JSONPath=".status.capacityCapped",description="Whether the pool capacity is too large to count exactly and has been capped"
// IPPool is the Schema for the ippools API.
type IPPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   IPPoolSpec   `json:"spec,omitempty"`
	Status IPPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// IPPoolList contains a list of IPPool.
type IPPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []IPPool `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &IPPool{}, &IPPoolList{})
}
