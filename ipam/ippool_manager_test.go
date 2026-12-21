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

package ipam

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"reflect"
	"slices"
	"time"

	"github.com/go-logr/logr"
	ipamv1 "github.com/metal3-io/ip-address-manager/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var (
	testObjectMeta = metav1.ObjectMeta{
		Name:      "abc",
		Namespace: "myns",
	}
	testObjectReference = &corev1.ObjectReference{
		Name: "abc",
	}
	capiClaimRef = &capipamv1.IPAddressClaimReference{
		Name: "abc",
	}
	capiPoolRef = &capipamv1.IPPoolReference{
		Name:     "abc",
		APIGroup: APIGroup,
		Kind:     "IPPool",
	}
	prefix24int32  = ptr.To(int32(24))
	testIPPoolName = "test-ippool"
)

// statusSubResource is the subresource name used for status patches in the
// write-ordering interceptor tests.
const statusSubResource = "status"

var _ = Describe("IPPool manager", func() {
	DescribeTable("Test Finalizers",
		func(ipPool *ipamv1.IPPool) {
			ipPoolMgr, err := NewIPPoolManager(nil, ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			ipPoolMgr.SetFinalizer()

			Expect(ipPool.ObjectMeta.Finalizers).To(ContainElement(
				ipamv1.IPPoolFinalizer,
			))

			ipPoolMgr.UnsetFinalizer()

			Expect(ipPool.ObjectMeta.Finalizers).NotTo(ContainElement(
				ipamv1.IPPoolFinalizer,
			))
		},
		Entry("No finalizers", &ipamv1.IPPool{}),
		Entry("Additional Finalizers", &ipamv1.IPPool{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{"foo"},
			},
		}),
	)

	type addressCountsTestCase struct {
		pool            []ipamv1.Pool
		inUse           int
		expectError     bool
		expectTotal     int64
		expectAvailable int64
	}

	DescribeTable("Test updateAddressCounts",
		func(tc addressCountsTestCase) {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: tc.pool,
				},
			}
			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			err = ipPoolMgr.updateAddressCounts(tc.inUse)

			if tc.expectError {
				Expect(err).To(HaveOccurred())
				// On error the count must be left unset.
				Expect(ipPool.Status.Capacity).To(BeNil())
				Expect(ipPool.Status.AvailableIPCount).To(BeNil())
				return
			}

			Expect(err).NotTo(HaveOccurred())
			Expect(ipPool.Status.Capacity).NotTo(BeNil())
			Expect(*ipPool.Status.Capacity).To(Equal(tc.expectTotal))
			Expect(ipPool.Status.AvailableIPCount).NotTo(BeNil())
			Expect(*ipPool.Status.AvailableIPCount).To(Equal(tc.expectAvailable))
		},
		Entry("single pool, some in use", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
			},
			inUse:           3,
			expectTotal:     11, // .10 through .20 inclusive
			expectAvailable: 8,
		}),
		Entry("multiple pools summed", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.30")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.34")),
				},
			},
			inUse:           2,
			expectTotal:     16, // 11 + 5
			expectAvailable: 14,
		}),
		Entry("over-allocated clamps available to zero", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
			},
			inUse:           15,
			expectTotal:     11,
			expectAvailable: 0,
		}),
		Entry("misconfigured pool returns error and leaves counts unset", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					// Start with neither End nor Subnet: size cannot be computed.
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
				},
			},
			inUse:       0,
			expectError: true,
		}),
		Entry("subnet-only pool", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.0.0/30")),
				},
			},
			inUse:           1,
			expectTotal:     3, // /30 has 4 addresses; the network address is excluded
			expectAvailable: 2,
		}),
		Entry("mixed start/end and subnet pools", addressCountsTestCase{
			pool: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
				{
					Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.1.0/30")),
				},
			},
			inUse:           4,
			expectTotal:     14, // 11 + 3
			expectAvailable: 10,
		}),
	)

	It("populates total and available IP counts through UpdateAddresses", func() {
		ipPool := &ipamv1.IPPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pool",
				Namespace: "myns",
			},
			Spec: ipamv1.IPPoolSpec{
				NamePrefix: "test",
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					},
				},
			},
		}
		// A single claim against this pool, so exactly one address gets allocated.
		ipClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-claim",
				Namespace: "myns",
			},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{
					Name:      "test-pool",
					Namespace: "myns",
				},
			},
		}

		c := fakeclient.NewClientBuilder().
			WithScheme(setupScheme()).
			WithObjects(ipClaim).
			WithStatusSubresource(
				&ipamv1.IPClaim{},
				&ipamv1.IPAddress{},
				&capipamv1.IPAddressClaim{},
				&capipamv1.IPAddress{},
			).
			Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		count, requeueAfter, err := ipPoolMgr.UpdateAddresses(context.TODO())
		Expect(err).NotTo(HaveOccurred())
		Expect(requeueAfter).To(BeZero())

		// Pool has 11 IPs (.10–.20 inclusive); one is now in use.
		Expect(count).To(Equal(1))
		Expect(ipPool.Status.Capacity).NotTo(BeNil())
		Expect(*ipPool.Status.Capacity).To(Equal(int64(11)))
		Expect(ipPool.Status.AvailableIPCount).NotTo(BeNil())
		Expect(*ipPool.Status.AvailableIPCount).To(Equal(int64(10)))
	})

	type testCaseUpdateAddressCounts struct {
		pools                    []ipamv1.Pool
		inUse                    int
		expectError              bool
		expectedCapacity         *int64
		expectedAvailableIPCount *int64
		expectedCapacityCapped   bool
	}

	DescribeTable("Test Capacity and AvailableIPCount computation",
		func(tc testCaseUpdateAddressCounts) {
			ipPool := &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{Name: "abc", Namespace: "myns"},
				Spec:       ipamv1.IPPoolSpec{Pools: tc.pools},
			}
			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			err = ipPoolMgr.updateAddressCounts(tc.inUse)
			if tc.expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}

			if tc.expectedCapacity == nil {
				Expect(ipPool.Status.Capacity).To(BeNil())
			} else {
				Expect(ipPool.Status.Capacity).NotTo(BeNil())
				Expect(*ipPool.Status.Capacity).To(Equal(*tc.expectedCapacity))
			}

			if tc.expectedAvailableIPCount == nil {
				Expect(ipPool.Status.AvailableIPCount).To(BeNil())
			} else {
				Expect(ipPool.Status.AvailableIPCount).NotTo(BeNil())
				Expect(*ipPool.Status.AvailableIPCount).To(Equal(*tc.expectedAvailableIPCount))
			}

			Expect(ipPool.Status.CapacityCapped).To(Equal(tc.expectedCapacityCapped))
		},
		Entry("Zero in-use: available equals capacity", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
			},
			inUse:                    0,
			expectedCapacity:         ptr.To(int64(11)),
			expectedAvailableIPCount: ptr.To(int64(11)),
		}),
		Entry("Some in-use: available is capacity minus in-use", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
				},
			},
			inUse:                    4,
			expectedCapacity:         ptr.To(int64(11)),
			expectedAvailableIPCount: ptr.To(int64(7)),
		}),
		Entry("Mixed IPv4 and IPv6 pools sum correctly", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")), //
				},
				{
					Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::")),
					End:   (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff")),
				},
			},
			inUse:                    2,
			expectedCapacity:         ptr.To(int64(65547)),
			expectedAvailableIPCount: ptr.To(int64(65545)),
		}),
		Entry("Two large pools overflow int64: capacity capped", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{Subnet: (*ipamv1.IPSubnetStr)(ptr.To("2001:db8::/65"))},
				{Subnet: (*ipamv1.IPSubnetStr)(ptr.To("2001:db9::/65"))},
			},
			inUse:                    0,
			expectedCapacity:         ptr.To(int64(math.MaxInt64)),
			expectedAvailableIPCount: nil,
			expectedCapacityCapped:   true,
		}),
		Entry("Single huge IPv6 pool too large to count: capacity capped", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{Subnet: (*ipamv1.IPSubnetStr)(ptr.To("2001:db8::/64"))},
			},
			inUse:                    0,
			expectedCapacity:         ptr.To(int64(math.MaxInt64)),
			expectedAvailableIPCount: nil,
			expectedCapacityCapped:   true,
		}),
		Entry("Unsizable pool (Start without End or Subnet): counts cleared, error", testCaseUpdateAddressCounts{
			pools: []ipamv1.Pool{
				{Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10"))},
			},
			inUse:       0,
			expectError: true,
			// capacity/available left nil, overflow false
		}),
	)

	type testCaseSetClusterOwnerRef struct {
		cluster     *clusterv1.Cluster
		ipPool      *ipamv1.IPPool
		expectError bool
	}

	DescribeTable("Test SetClusterOwnerRef",
		func(tc testCaseSetClusterOwnerRef) {
			ipPoolMgr, err := NewIPPoolManager(nil, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())
			err = ipPoolMgr.SetClusterOwnerRef(tc.cluster)
			if tc.expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
				_, err := findOwnerRefFromList(tc.ipPool.OwnerReferences,
					tc.cluster.TypeMeta, tc.cluster.ObjectMeta)
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("Cluster missing", testCaseSetClusterOwnerRef{
			expectError: true,
		}),
		Entry("no previous ownerref", testCaseSetClusterOwnerRef{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc-cluster",
				},
			},
		}),
		Entry("previous ownerref", testCaseSetClusterOwnerRef{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
					OwnerReferences: []metav1.OwnerReference{
						{
							Name: "def",
						},
					},
				},
			},
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc-cluster",
				},
			},
		}),
		Entry("ownerref present", testCaseSetClusterOwnerRef{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
					OwnerReferences: []metav1.OwnerReference{
						{
							Name: "def",
						},
						{
							Name: "abc-cluster",
						},
					},
				},
			},
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc-cluster",
				},
			},
		}),
	)

	type testGetIndexes struct {
		ipPool              *ipamv1.IPPool
		addresses           []*ipamv1.IPAddress
		capiAddresses       []*capipamv1.IPAddress
		expectError         bool
		expectedAddresses   map[ipamv1.IPAddressStr]string
		expectedAllocations map[string]ipamv1.IPAddressStr
	}

	DescribeTable("Test getIndexes",
		func(tc testGetIndexes) {
			objects := make([]client.Object, 0, len(tc.addresses)+len(tc.capiAddresses))
			for _, address := range tc.addresses {
				objects = append(objects, address)
			}
			for _, address := range tc.capiAddresses {
				objects = append(objects, address)
			}
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			previousAllocations := tc.ipPool.Status.Allocations
			if previousAllocations == nil {
				previousAllocations = make(map[string]ipamv1.IPAddressStr)
			}

			addressMap, err := ipPoolMgr.getIndexes(context.TODO())
			if tc.expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(addressMap).To(Equal(tc.expectedAddresses))
			Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
			if !reflect.DeepEqual(previousAllocations, tc.ipPool.Status.Allocations) {
				Expect(tc.ipPool.Status.LastUpdated.IsZero()).To(BeFalse())
			} else {
				Expect(tc.ipPool.Status.LastUpdated.IsZero()).To(BeTrue())
			}

		},
		Entry("No addresses", testGetIndexes{
			ipPool:              &ipamv1.IPPool{},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
		}),
		Entry("addresses", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: testObjectMeta,
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd": ipamv1.IPAddressStr("bcde"),
					},
				},
			},
			addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-0",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd1",
						Pool:    *testObjectReference,
						Claim:   *testObjectReference,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "bbc-1",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd2",
						Pool: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-2",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd3",
						Pool:    corev1.ObjectReference{},
						Claim:   *testObjectReference,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-3",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd4",
						Pool: corev1.ObjectReference{
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{},
					},
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("abcd1"): "abc",
				ipamv1.IPAddressStr("bcde"):  "",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("abcd1"),
			},
		}),
		Entry("capi addresses", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: testObjectMeta,
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"cbcd": "cbcde",
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc-0",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "cabcd1",
						PoolRef:  *capiPoolRef,
						ClaimRef: *capiClaimRef,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cbbc-1",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address: "cabcd2",
						PoolRef: capipamv1.IPPoolReference{
							Name: "cbbc",
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cbbc",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc-2",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "cabcd3",
						PoolRef:  capipamv1.IPPoolReference{},
						ClaimRef: *capiClaimRef,
					},
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				"cabcd1": "abc",
				"cbcde":  "",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": "cabcd1",
			},
		}),
		Entry("metal3 addresses and capi addresses", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: testObjectMeta,
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd":  "bcde",
						"cbcd": "cbcde",
					},
				},
			},
			addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-0",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd1",
						Pool:    *testObjectReference,
						Claim:   *testObjectReference,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "bbc-1",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd2",
						Pool: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-2",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd3",
						Pool:    corev1.ObjectReference{},
						Claim:   *testObjectReference,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-3",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd4",
						Pool: corev1.ObjectReference{
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{},
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cbbc-1",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address: "cabcd2",
						PoolRef: capipamv1.IPPoolReference{
							Name: "cbbc",
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cbbc",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc-2",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "cabcd3",
						PoolRef:  capipamv1.IPPoolReference{},
						ClaimRef: *capiClaimRef,
					},
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				"abcd1": "abc",
				"bcde":  "",
				"cbcde": "",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": "abcd1",
			},
		}),
		Entry("metal3 addresses and capi addresses 2", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: testObjectMeta,
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd":  "bcde",
						"cbcd": "cbcde",
					},
				},
			},
			addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "bbc-1",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd2",
						Pool: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "bbc",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-2",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd3",
						Pool:    corev1.ObjectReference{},
						Claim:   *testObjectReference,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc-3",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "abcd4",
						Pool: corev1.ObjectReference{
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{},
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc-0",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "cabcd1",
						PoolRef:  *capiPoolRef,
						ClaimRef: *capiClaimRef,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cbbc-1",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address: "cabcd2",
						PoolRef: capipamv1.IPPoolReference{
							Name: "cbbc",
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cbbc",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc-2",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "cabcd3",
						PoolRef:  capipamv1.IPPoolReference{},
						ClaimRef: *capiClaimRef,
					},
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				"bcde":   "",
				"cabcd1": "abc",
				"cbcde":  "",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": "cabcd1",
			},
		}),
		Entry("IPPool with deletion timestamp (metal3 addresses)", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &timeNow,
				},
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd": ipamv1.IPAddressStr("bcde"),
					},
				},
			},
			addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "inUseClaim",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.11"),
						Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						Prefix:  24,
					},
				},
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
		}),
		Entry("IPPool with deletion timestamp (capi addresses)", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &timeNow,
				},
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd": "bcde",
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "inUseClaim",
						},
						Address: "192.168.1.11",
						Gateway: *ptr.To("192.168.0.1"),
						Prefix:  prefix24int32,
					},
				},
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
		}),
		Entry("IPPool with deletion timestamp (metal3 and capi addresses)", testGetIndexes{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &timeNow,
				},
				Spec: ipamv1.IPPoolSpec{
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"bcd": "bcde",
					},
				},
			},
			addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "inUseClaim",
							Namespace: "myns",
						},
						Address: "192.168.1.11",
						Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						Prefix:  24,
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcpref-192-168-1-12",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name: "cabc",
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "inUseClaim",
						},
						Address: "192.168.1.12",
						Gateway: *(ptr.To("192.168.0.1")),
						Prefix:  prefix24int32,
					},
				},
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
		}),
	)

	var ipPoolMeta = metav1.ObjectMeta{
		Name:      "abc",
		Namespace: "myns",
	}

	type testCaseUpdateAddresses struct {
		ipPool                       *ipamv1.IPPool
		ipClaims                     []*ipamv1.IPClaim
		ipAddresses                  []*ipamv1.IPAddress
		ipAddressClaims              []*capipamv1.IPAddressClaim
		capiAddresses                []*capipamv1.IPAddress
		expectRequeue                bool
		expectError                  bool
		expectedNbAllocations        int
		expectedAllocations          map[string]ipamv1.IPAddressStr
		expectClearedErrorClaims     []string
		expectClearedErrorCapiClaims []string
		expectPreservedM3Refs        map[string]string
		expectPreservedCAPIRefs      map[string]string
		expectMovingClaims           []string
		expectDeletedClaims          []string
	}

	It("UpdateAddresses keeps the IP of a terminating Metal3 IPAddress reserved", func() {
		// The pool has only one IP. A deleted Metal3 claim holds it, and its
		// IPAddress has another finalizer, so it stays terminating.
		now := metav1.Now()
		ipPool := &ipamv1.IPPool{
			ObjectMeta: ipPoolMeta,
			Spec: ipamv1.IPPoolSpec{
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					},
				},
				Prefix:     24,
				NamePrefix: "abcpref",
			},
			Status: ipamv1.IPPoolStatus{
				Allocations: map[string]ipamv1.IPAddressStr{"m3-claim": "192.168.0.11"},
			},
		}
		ipClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "m3-claim",
				Namespace:         "myns",
				DeletionTimestamp: &now,
				Finalizers:        []string{ipamv1.IPClaimFinalizer},
			},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
			Status: ipamv1.IPClaimStatus{
				Address: &corev1.ObjectReference{Name: "abcpref-192-168-0-11", Namespace: "myns"},
			},
		}
		ipAddress := &ipamv1.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "abcpref-192-168-0-11",
				Namespace:  "myns",
				Finalizers: []string{ipamv1.IPAddressFinalizer, "example.com/other"},
			},
			Spec: ipamv1.IPAddressSpec{
				Address: "192.168.0.11",
				Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
				Claim:   corev1.ObjectReference{Name: "m3-claim", Namespace: "myns"},
			},
		}
		ipAddressClaim := &capipamv1.IPAddressClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "capi-claim", Namespace: "myns"},
			Spec:       capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
		}
		objects := []client.Object{ipPool, ipClaim, ipAddress, ipAddressClaim}
		c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
			WithStatusSubresource(objects...).WithObjects(objects...).Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		// The reserved IP is the only IP, so the CAPI pass reports the pool as exhausted.
		_, requeueAfter, err := ipPoolMgr.UpdateAddresses(context.TODO())
		// The error decides the requeue. It uses the shorter wait for the
		// terminating IPAddress, not the delay for the exhausted pool.
		var reconcileError ReconcileError
		Expect(errors.As(err, &reconcileError)).To(BeTrue(), "expected a ReconcileError, got %v", err)
		Expect(reconcileError.IsTransient()).To(BeTrue())
		Expect(reconcileError.GetRequeueAfter()).To(Equal(requeueAfterIPAddressDeletion))
		Expect(requeueAfter).To(BeZero(), "the duration is set only when there is no error")
		Expect(ipPool.Status.Allocations).To(HaveKeyWithValue("m3-claim", ipamv1.IPAddressStr("192.168.0.11")))

		// The IPAddress is terminating, and the claim keeps its finalizer.
		addr := &ipamv1.IPAddress{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddress), addr)).To(Succeed())
		Expect(addr.DeletionTimestamp.IsZero()).To(BeFalse())
		claim := &ipamv1.IPClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), claim)).To(Succeed())
		Expect(claim.Finalizers).To(ContainElement(ipamv1.IPClaimFinalizer))

		// The CAPI claim does not get the reserved IP.
		capiAddrs := capipamv1.IPAddressList{}
		Expect(c.List(context.TODO(), &capiAddrs)).To(Succeed())
		Expect(capiAddrs.Items).To(BeEmpty(), "the CAPI claim must not get the IP of the terminating IPAddress")
		capiClaim := &capipamv1.IPAddressClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddressClaim), capiClaim)).To(Succeed())
		Expect(capiClaim.Status.AddressRef.Name).To(BeEmpty())
		Expect(capiClaim.Status.Conditions).To(ContainElement(
			HaveField("Reason", Equal(capipamv1.IPAddressClaimReadyPoolExhaustedReason))))
	})

	It("UpdateAddresses releases the IP after the terminating IPAddress is gone", func() {
		now := metav1.Now()
		ipPool := &ipamv1.IPPool{
			ObjectMeta: ipPoolMeta,
			Spec: ipamv1.IPPoolSpec{
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					},
				},
				Prefix:     24,
				NamePrefix: "abcpref",
			},
			Status: ipamv1.IPPoolStatus{
				Allocations: map[string]ipamv1.IPAddressStr{"m3-claim": "192.168.0.11"},
			},
		}
		ipClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "m3-claim",
				Namespace:         "myns",
				DeletionTimestamp: &now,
				Finalizers:        []string{ipamv1.IPClaimFinalizer},
			},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
		}
		ipAddress := &ipamv1.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "abcpref-192-168-0-11",
				Namespace:  "myns",
				Finalizers: []string{ipamv1.IPAddressFinalizer, "example.com/other"},
			},
			Spec: ipamv1.IPAddressSpec{
				Address: "192.168.0.11",
				Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
				Claim:   corev1.ObjectReference{Name: "m3-claim", Namespace: "myns"},
			},
		}
		objects := []client.Object{ipPool, ipClaim, ipAddress}
		c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
			WithStatusSubresource(objects...).WithObjects(objects...).Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		By("Reconciling while the IPAddress is terminating")
		nb, requeueAfter, err := ipPoolMgr.UpdateAddresses(context.TODO())
		// A terminating IPAddress is not an error. The pool is requeued, and the
		// terminating allocation is still counted, so the IPPool finalizer is not removed.
		Expect(err).NotTo(HaveOccurred())
		Expect(requeueAfter).To(Equal(requeueAfterIPAddressDeletion))
		Expect(nb).To(Equal(1))
		Expect(ipPool.Status.Allocations).To(HaveKeyWithValue("m3-claim", ipamv1.IPAddressStr("192.168.0.11")))
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), &ipamv1.IPClaim{})).To(Succeed(),
			"the IPClaim must keep its finalizer while the IPAddress is terminating")

		By("Removing the other finalizer, so the IPAddress is gone")
		addr := &ipamv1.IPAddress{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddress), addr)).To(Succeed())
		addr.Finalizers = nil
		Expect(c.Update(context.TODO(), addr)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddress), &ipamv1.IPAddress{}))).To(BeTrue())

		nb, requeueAfter, err = ipPoolMgr.UpdateAddresses(context.TODO())
		Expect(err).NotTo(HaveOccurred())
		Expect(requeueAfter).To(BeZero())
		Expect(nb).To(Equal(0))
		Expect(ipPool.Status.Allocations).NotTo(HaveKey("m3-claim"))
		Expect(apierrors.IsNotFound(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), &ipamv1.IPClaim{}))).To(BeTrue(),
			"the IPClaim finalizer must be removed after the IPAddress is gone")
	})

	It("UpdateAddresses does not give an IP that the Metal3 pass allocated to a CAPI claim when the cache is stale", func() {
		// The pool has only one free IP.
		ipPool := &ipamv1.IPPool{
			ObjectMeta: ipPoolMeta,
			Spec: ipamv1.IPPoolSpec{
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					},
				},
				Prefix:     24,
				NamePrefix: "abcpref",
			},
			Status: ipamv1.IPPoolStatus{
				Allocations: map[string]ipamv1.IPAddressStr{},
			},
		}
		ipClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "m3-claim", Namespace: "myns"},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
		}
		ipAddressClaim := &capipamv1.IPAddressClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "capi-claim", Namespace: "myns"},
			Spec:       capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
		}
		objects := []client.Object{ipPool, ipClaim, ipAddressClaim}
		c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
			WithStatusSubresource(objects...).WithObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				// Simulate a stale cache: a list does not show the Metal3
				// IPAddresses that were created in this reconcile.
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := cl.List(ctx, list, opts...); err != nil {
						return err
					}
					if addrs, ok := list.(*ipamv1.IPAddressList); ok {
						addrs.Items = nil
					}
					return nil
				},
			}).Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		// The Metal3 pass takes the only IP, so the CAPI pass must see the pool as exhausted.
		_, _, err = ipPoolMgr.UpdateAddresses(context.TODO())
		Expect(err).To(HaveOccurred())

		capiAddrs := capipamv1.IPAddressList{}
		Expect(c.List(context.TODO(), &capiAddrs)).To(Succeed())
		Expect(capiAddrs.Items).To(BeEmpty(), "the CAPI claim must not get the IP that the Metal3 claim holds")

		m3Claim := &ipamv1.IPClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), m3Claim)).To(Succeed())
		Expect(m3Claim.Status.Address).NotTo(BeNil())
		Expect(ipPool.Status.Allocations).To(HaveKeyWithValue("m3-claim", ipamv1.IPAddressStr("192.168.0.11")))

		capiClaim := &capipamv1.IPAddressClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddressClaim), capiClaim)).To(Succeed())
		Expect(capiClaim.Status.AddressRef.Name).To(BeEmpty())
		Expect(capiClaim.Status.Conditions).To(ContainElement(
			HaveField("Reason", Equal(capipamv1.IPAddressClaimReadyPoolExhaustedReason))))
	})

	It("UpdateAddresses requeues now when a create conflicts and an IPAddress is terminating", func() {
		now := metav1.Now()
		ipPool := &ipamv1.IPPool{
			ObjectMeta: ipPoolMeta,
			Spec: ipamv1.IPPoolSpec{
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.12")),
					},
				},
				Prefix:     24,
				NamePrefix: "abcpref",
			},
			Status: ipamv1.IPPoolStatus{
				Allocations: map[string]ipamv1.IPAddressStr{"a-claim": "192.168.0.11"},
			},
		}
		// a-claim is deleted, but another finalizer keeps its IPAddress terminating.
		deletedClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "a-claim",
				Namespace:         "myns",
				DeletionTimestamp: &now,
				Finalizers:        []string{ipamv1.IPClaimFinalizer},
			},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
		}
		terminatingAddress := &ipamv1.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "abcpref-192-168-0-11",
				Namespace:  "myns",
				Finalizers: []string{ipamv1.IPAddressFinalizer, "example.com/other"},
			},
			Spec: ipamv1.IPAddressSpec{
				Address: "192.168.0.11",
				Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
				Claim:   corev1.ObjectReference{Name: "a-claim", Namespace: "myns"},
			},
		}
		// b-claim gets 192.168.0.12, but an IPAddress for it already exists
		// and the stale cache does not show it, so the create conflicts.
		existingAddress := &ipamv1.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "abcpref-192-168-0-12",
				Namespace:  "myns",
				Finalizers: []string{ipamv1.IPAddressFinalizer},
			},
			Spec: ipamv1.IPAddressSpec{
				Address: "192.168.0.12",
				Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
				Claim:   corev1.ObjectReference{Name: "other-claim", Namespace: "myns"},
			},
		}
		newClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "b-claim", Namespace: "myns"},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
		}
		objects := []client.Object{ipPool, deletedClaim, terminatingAddress, existingAddress, newClaim}
		c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
			WithStatusSubresource(objects...).WithObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				// Simulate a stale cache: a list does not show existingAddress.
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := cl.List(ctx, list, opts...); err != nil {
						return err
					}
					if addrs, ok := list.(*ipamv1.IPAddressList); ok {
						visible := addrs.Items[:0]
						for _, addr := range addrs.Items {
							if addr.Name != existingAddress.Name {
								visible = append(visible, addr)
							}
						}
						addrs.Items = visible
					}
					return nil
				},
			}).Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		_, requeueAfter, err := ipPoolMgr.UpdateAddresses(context.TODO())
		// The conflict asks for a requeue now (0s). This must win over the
		// longer wait for the terminating IPAddress.
		var reconcileError ReconcileError
		Expect(errors.As(err, &reconcileError)).To(BeTrue(), "expected a ReconcileError, got %v", err)
		Expect(reconcileError.IsTransient()).To(BeTrue())
		Expect(reconcileError.GetRequeueAfter()).To(BeZero())
		Expect(requeueAfter).To(BeZero(), "the duration is set only when there is no error")

		// The terminating IPAddress keeps its IP, and b-claim is not linked.
		Expect(ipPool.Status.Allocations).To(HaveKeyWithValue("a-claim", ipamv1.IPAddressStr("192.168.0.11")))
		Expect(ipPool.Status.Allocations).NotTo(HaveKey("b-claim"))
	})

	It("UpdateAddresses does not give a CAPI claim the IP of a Metal3 create that conflicts when the cache is stale", func() {
		// The pool has only one IP. A Metal3 IPAddress for it already exists,
		// but the stale cache does not show it.
		ipPool := &ipamv1.IPPool{
			ObjectMeta: ipPoolMeta,
			Spec: ipamv1.IPPoolSpec{
				Pools: []ipamv1.Pool{
					{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					},
				},
				Prefix:     24,
				NamePrefix: "abcpref",
			},
			Status: ipamv1.IPPoolStatus{
				Allocations: map[string]ipamv1.IPAddressStr{},
			},
		}
		existingAddress := &ipamv1.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "abcpref-192-168-0-11",
				Namespace:  "myns",
				Finalizers: []string{ipamv1.IPAddressFinalizer},
			},
			Spec: ipamv1.IPAddressSpec{
				Address: "192.168.0.11",
				Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
				Claim:   corev1.ObjectReference{Name: "other-claim", Namespace: "myns"},
			},
		}
		ipClaim := &ipamv1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "m3-claim", Namespace: "myns"},
			Spec: ipamv1.IPClaimSpec{
				Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"},
			},
		}
		ipAddressClaim := &capipamv1.IPAddressClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "capi-claim", Namespace: "myns"},
			Spec:       capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
		}
		objects := []client.Object{ipPool, existingAddress, ipClaim, ipAddressClaim}
		c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
			WithStatusSubresource(objects...).WithObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				// Simulate a stale cache: a list does not show the Metal3 IPAddresses.
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := cl.List(ctx, list, opts...); err != nil {
						return err
					}
					if addrs, ok := list.(*ipamv1.IPAddressList); ok {
						addrs.Items = nil
					}
					return nil
				},
			}).Build()

		ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
		Expect(err).NotTo(HaveOccurred())

		// The Metal3 create conflicts, so the reconcile is requeued.
		_, _, err = ipPoolMgr.UpdateAddresses(context.TODO())
		var reconcileError ReconcileError
		Expect(errors.As(err, &reconcileError)).To(BeTrue(), "expected a ReconcileError, got %v", err)
		Expect(reconcileError.IsTransient()).To(BeTrue())

		// The CAPI pass must not allocate the IP of the existing Metal3 IPAddress.
		capiAddrs := capipamv1.IPAddressList{}
		Expect(c.List(context.TODO(), &capiAddrs)).To(Succeed())
		Expect(capiAddrs.Items).To(BeEmpty(), "the CAPI claim must not get the IP of the existing Metal3 IPAddress")

		capiClaim := &capipamv1.IPAddressClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddressClaim), capiClaim)).To(Succeed())
		Expect(capiClaim.Status.AddressRef.Name).To(BeEmpty())
		Expect(capiClaim.Status.Conditions).To(ContainElement(
			HaveField("Reason", Equal(capipamv1.IPAddressClaimReadyPoolExhaustedReason))))

		// The Metal3 claim is not linked to the IPAddress of a different claim.
		m3Claim := &ipamv1.IPClaim{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), m3Claim)).To(Succeed())
		Expect(m3Claim.Status.Address).To(BeNil())
		Expect(ipPool.Status.Allocations).NotTo(HaveKey("m3-claim"))
	})

	DescribeTable("Test UpdateAddresses",
		func(tc testCaseUpdateAddresses) {
			objects := make([]client.Object, 0, len(tc.ipAddresses)+len(tc.ipClaims)+len(tc.capiAddresses)+len(tc.ipAddressClaims))
			for _, address := range tc.ipAddresses {
				objects = append(objects, address)
			}
			for _, claim := range tc.ipClaims {
				objects = append(objects, claim)
			}
			for _, address := range tc.capiAddresses {
				objects = append(objects, address)
			}
			for _, claim := range tc.ipAddressClaims {
				objects = append(objects, claim)
			}
			if tc.ipPool.Name == "" {
				tc.ipPool.Name = testIPPoolName
			}
			objects = append(objects, tc.ipPool)
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithStatusSubresource(objects...).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			nbAllocations, _, err := ipPoolMgr.UpdateAddresses(context.TODO())
			if tc.expectRequeue || tc.expectError {
				Expect(err).To(HaveOccurred())
				if tc.expectRequeue {
					Expect(err).To(BeAssignableToTypeOf(ReconcileError{}))
				} else {
					Expect(err).NotTo(BeAssignableToTypeOf(ReconcileError{}))
				}
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(nbAllocations).To(Equal(tc.expectedNbAllocations))
			Expect(tc.ipPool.Status.LastUpdated).ToNot(BeNil())
			if tc.expectedAllocations != nil {
				Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
			} else {
				Expect(tc.ipPool.Status.Allocations).To(HaveLen(tc.expectedNbAllocations))
			}

			// get list of IPAddress objects
			addressObjects := ipamv1.IPClaimList{}
			opts := &client.ListOptions{}
			err = c.List(context.TODO(), &addressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			// Iterate over the IPAddress objects to find all indexes and objects
			for _, claim := range addressObjects.Items {
				// Checked separately below.
				if _, ok := tc.expectPreservedM3Refs[claim.Name]; ok {
					continue
				}
				// Checked separately below.
				if slices.Contains(tc.expectMovingClaims, claim.Name) {
					continue
				}
				if claim.DeletionTimestamp.IsZero() && claim.Status.ErrorMessage == nil {
					Expect(claim.Status.Address).NotTo(BeNil())
					// The claim status must reference an existing IPAddress object.
					existingAddr := &ipamv1.IPAddress{}
					err = c.Get(context.TODO(), client.ObjectKey{
						Name:      claim.Status.Address.Name,
						Namespace: tc.ipPool.Namespace,
					}, existingAddr)
					Expect(err).NotTo(HaveOccurred())
				}
			}

			// get list of IPAddress objects
			capiAddressObjects := capipamv1.IPAddressClaimList{}
			err = c.List(context.TODO(), &capiAddressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			// Iterate over the IPAddress objects to find all indexes and objects
			for _, claim := range capiAddressObjects.Items {
				// Checked separately below
				if _, ok := tc.expectPreservedCAPIRefs[claim.Name]; ok {
					continue
				}
				// Checked separately below.
				if slices.Contains(tc.expectMovingClaims, claim.Name) {
					continue
				}
				if claim.DeletionTimestamp.IsZero() && !anyErrorInExistingClaim(claim) {
					Expect(claim.Status.AddressRef).NotTo(BeNil())
					Expect(claim.Status.AddressRef.Name).NotTo(BeEmpty())
					// The claim status must reference an existing IPAddress object.
					existingAddr := &capipamv1.IPAddress{}
					err = c.Get(context.TODO(), client.ObjectKey{
						Name:      claim.Status.AddressRef.Name,
						Namespace: tc.ipPool.Namespace,
					}, existingAddr)
					Expect(err).NotTo(HaveOccurred())
				}
			}

			// A claim that already has a valid allocation must not retain a
			// stale error after reconcile (regression test for the stale
			// "Exhausted IP Pools" freeze).
			for _, name := range tc.expectClearedErrorClaims {
				claim := &ipamv1.IPClaim{}
				err = c.Get(context.TODO(), client.ObjectKey{Name: name, Namespace: "myns"}, claim)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim.Status.ErrorMessage).To(BeNil(),
					"expected stale ErrorMessage to be cleared on IPClaim %s", name)
				Expect(claim.Status.Address).NotTo(BeNil())
			}
			for _, name := range tc.expectClearedErrorCapiClaims {
				claim := &capipamv1.IPAddressClaim{}
				err = c.Get(context.TODO(), client.ObjectKey{Name: name, Namespace: "myns"}, claim)
				Expect(err).NotTo(HaveOccurred())
				Expect(anyErrorInExistingClaim(*claim)).To(BeFalse(),
					"expected stale failure condition to be cleared on IPAddressClaim %s", name)
				Expect(claim.Status.AddressRef.Name).NotTo(BeEmpty())
			}
			// A claim whose referenced IPAddress is absent (e.g. in transit
			// during a clusterctl move) must keep its reference unchanged: the
			// manager must neither clear it nor re-allocate a different address.
			for name, ref := range tc.expectPreservedM3Refs {
				claim := &ipamv1.IPClaim{}
				err = c.Get(context.TODO(), client.ObjectKey{
					Name:      name,
					Namespace: tc.ipPool.Namespace,
				}, claim)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim.Status.Address).NotTo(BeNil(),
					"expected preserved reference on IPClaim %s", name)
				Expect(claim.Status.Address.Name).To(Equal(ref),
					"expected reference on IPClaim %s to be preserved unchanged", name)
			}
			for name, ref := range tc.expectPreservedCAPIRefs {
				claim := &capipamv1.IPAddressClaim{}
				err = c.Get(context.TODO(), client.ObjectKey{
					Name:      name,
					Namespace: tc.ipPool.Namespace,
				}, claim)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim.Status.AddressRef.Name).To(Equal(ref),
					"expected reference on IPAddressClaim %s to be preserved unchanged", name)
			}
			// A claim being moved by clusterctl must be left entirely
			// untouched: no IPAddress object may be created for it, so the
			// controller does not race clusterctl's own IPAddress recreation.
			for _, name := range tc.expectMovingClaims {
				addrList := ipamv1.IPAddressList{}
				Expect(c.List(context.TODO(), &addrList, opts)).To(Succeed())
				for _, addr := range addrList.Items {
					Expect(addr.Spec.Claim.Name).NotTo(Equal(name),
						"expected no IPAddress created for moving IPClaim %s", name)
				}
				capiAddrList := capipamv1.IPAddressList{}
				Expect(c.List(context.TODO(), &capiAddrList, opts)).To(Succeed())
				for _, addr := range capiAddrList.Items {
					Expect(addr.Spec.ClaimRef.Name).NotTo(Equal(name),
						"expected no IPAddress created for moving IPAddressClaim %s", name)
				}
			}
			// A terminating claim must have its finalizer removed so it can be
			// garbage-collected, even when it carries a move label (the move
			// guard must not block finalizer cleanup).
			for _, name := range tc.expectDeletedClaims {
				m3 := &ipamv1.IPClaim{}
				m3Err := c.Get(context.TODO(), client.ObjectKey{Name: name, Namespace: "myns"}, m3)
				capi := &capipamv1.IPAddressClaim{}
				capiErr := c.Get(context.TODO(), client.ObjectKey{Name: name, Namespace: "myns"}, capi)
				// Each case creates only one claim type, so the other type's
				// Get always returns NotFound. Require BOTH to be NotFound so
				// the assertion actually proves the created claim was deleted.
				Expect(apierrors.IsNotFound(m3Err) && apierrors.IsNotFound(capiErr)).To(BeTrue(),
					"expected terminating claim %s to have its finalizer removed and be deleted", name)
			}
		},
		Entry("No Claims", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
		}),
		Entry("Claim and IP exist", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-11",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcd",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abcd",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-12",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abce",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-12",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abcf",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
						},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-13",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.11"),
						Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						Prefix:  24,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-12",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abce",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.12"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-13",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abcf",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.13"),
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc":  ipamv1.IPAddressStr("192.168.1.11"),
				"abce": ipamv1.IPAddressStr("192.168.1.12"),
			},
			expectedNbAllocations: 2,
		}),
		Entry("IPAddressClaim and IP exist", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "abcpref-192-168-1-11",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcd",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name: "abcd",
						},
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "abcpref-192-168-1-12",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abce",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "abcpref-192-168-1-12",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abcf",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							IPAddressClaimFinalizer,
						},
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "abcpref-192-168-1-13",
						},
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef:  *capiPoolRef,
						ClaimRef: *capiClaimRef,
						Address:  "192.168.1.11",
						Gateway:  *ptr.To("192.168.0.1"),
						Prefix:   prefix24int32,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-12",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "abce",
						},
						Address: "192.168.1.12",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-13",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "abcf",
						},
						Address: "192.168.1.13",
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc":  "192.168.1.11",
				"abce": "192.168.1.12",
			},
			expectedNbAllocations: 2,
		}),
		Entry("Both IPClaim and IPAddressClaim and IP exist", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-11",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcd",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abcd",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-12",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abce",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-12",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abcf",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
						},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-13",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Address: "192.168.1.11",
						Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						Prefix:  24,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-12",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abce",
							Namespace: "myns",
						},
						Address: "192.168.1.12",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-13",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "abcf",
							Namespace: "myns",
						},
						Address: "192.168.1.13",
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name: "cabc",
						},
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "cabcpref-192-168-1-14",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcd",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name: "cabcd",
						},
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "cabcpref-192-168-1-15",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabce",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "cabcpref-192-168-1-15",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "cabcf",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							IPAddressClaimFinalizer,
						},
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "cabcpref-192-168-1-16",
						},
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcpref-192-168-1-14",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name: "cabc",
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cabc",
						},
						Address: "192.168.1.14",
						Gateway: *(ptr.To("192.168.0.1")),
						Prefix:  prefix24int32,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcpref-192-168-1-15",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cabce",
						},
						Address: "192.168.1.15",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcpref-192-168-1-16",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "cabcf",
						},
						Address: "192.168.1.16",
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc":   "192.168.1.11",
				"abce":  "192.168.1.12",
				"cabce": "192.168.1.15",
			},
			expectedNbAllocations: 3,
		}),
		Entry("Both IPClaim and IPAddressClaim present with error in existing claims", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcd",
						Namespace: "myns",
						Annotations: map[string]string{
							IPAddressAnnotation: "192.168.2.11",
						},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						ErrorMessage: ptr.To("Requested IP not available"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abce",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcd",
						Namespace: "myns",
						Annotations: map[string]string{
							IPAddressAnnotation: "192.168.2.11",
						},
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						Conditions: []metav1.Condition{
							{
								Type:               capipamv1.IPAddressClaimReadyCondition,
								Status:             metav1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
								Reason:             capipamv1.IPAddressClaimReadyAllocationFailedReason,
								Message:            "Requested IP not available",
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabce",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abce":  "192.168.0.11",
				"cabce": "192.168.0.12",
			},
			expectedNbAllocations: 2,
			expectRequeue:         true,
		}),
		Entry("Exhausted IPClaim without address is retried and allocated once an IP is free", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "abcd", Namespace: "myns"},
				Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				Status:     ipamv1.IPClaimStatus{ErrorMessage: ptr.To("Exhausted IP Pools")},
			}},
			expectedAllocations:      map[string]ipamv1.IPAddressStr{"abcd": "192.168.0.11"},
			expectedNbAllocations:    1,
			expectClearedErrorClaims: []string{"abcd"},
		}),
		Entry("Exhausted IPAddressClaim without address is retried and allocated once an IP is free", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "cabcd", Namespace: "myns"},
				Spec:       capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
				Status: capipamv1.IPAddressClaimStatus{Conditions: []metav1.Condition{{
					Type:               capipamv1.IPAddressClaimReadyCondition,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Now(),
					Reason:             capipamv1.IPAddressClaimReadyAllocationFailedReason,
					Message:            "Exhausted IP Pools",
				}}},
			}},
			expectedAllocations:          map[string]ipamv1.IPAddressStr{"cabcd": "192.168.0.11"},
			expectedNbAllocations:        1,
			expectClearedErrorCapiClaims: []string{"cabcd"},
		}),
		Entry("Exhausted pool returns a transient error but still allocates the other claim", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "abcd", Namespace: "myns"},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "abce", Namespace: "myns"},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
			},
			expectedNbAllocations: 1,
			expectRequeue:         true,
		}),
		Entry("Plain error alongside a transient error still returns a transient error", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "abcd",
						Namespace:   "myns",
						Annotations: map[string]string{IPAddressAnnotation: "not-an-ip"},
					},
					Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "abce", Namespace: "myns"},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "abcf", Namespace: "myns"},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
			},
			expectedNbAllocations: 1,
			expectRequeue:         true,
		}),
		Entry("Only a plain error returns a non-ReconcileError", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "abcd",
					Namespace:   "myns",
					Annotations: map[string]string{IPAddressAnnotation: "not-an-ip"},
				},
				Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
			}},
			expectedNbAllocations: 0,
			expectError:           true,
		}),
		Entry("Both IPClaim and IPAddressClaim present with error in existing claims and deletion timestamp", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcd",
						Namespace: "myns",
						Annotations: map[string]string{
							IPAddressAnnotation: "192.168.2.11",
						},
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
							"metal3data.infrastructure.cluster.x-k8s.io",
						},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						ErrorMessage: ptr.To("Requested IP not available"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abce",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabcd",
						Namespace: "myns",
						Annotations: map[string]string{
							IPAddressAnnotation: "192.168.2.11",
						},
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
							"metal3data.infrastructure.cluster.x-k8s.io",
						},
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						Conditions: []metav1.Condition{
							{
								Type:               capipamv1.IPAddressClaimReadyCondition,
								Status:             metav1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
								Reason:             capipamv1.IPAddressClaimReadyAllocationFailedReason,
								Message:            "Requested IP not available",
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabce",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abce":  "192.168.0.11",
				"cabce": "192.168.0.12",
			},
			expectedNbAllocations: 2,
		}),
		Entry("IPClaim with deletion timestamp and finalizers", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "inUseClaim",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
							"metal3data.infrastructure.cluster.x-k8s.io",
						},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-1-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "inUseClaim",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.11"),
						Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						Prefix:  24,
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"inUseClaim": ipamv1.IPAddressStr("192.168.1.11"),
			},
			expectedNbAllocations: 1,
		}),
		Entry("Random strategy: new IPClaim gets IP within pool range", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix:         "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abc",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
			},
			expectedNbAllocations: 1,
		}),
		Entry("Random strategy: new CAPI IPAddressClaim gets IP within pool range", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix:         "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cabc",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
				},
			},
			expectedNbAllocations: 1,
		}),
		Entry("Random strategy: multiple claims get unique IPs", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix:         "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "claim1",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "claim2",
						Namespace: "myns",
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "caclaim1",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
				},
			},
			expectedNbAllocations: 3,
		}),
		Entry("Stale error on already-allocated metal3 IPClaim is cleared", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.1.11")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					// The claim is already allocated in the pool ledger.
					Allocations: map[string]ipamv1.IPAddressStr{
						"stale-claim": ipamv1.IPAddressStr("192.168.1.11"),
					},
				},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "stale-claim",
						UID:        "stale-claim-uid",
						Namespace:  "myns",
						Finalizers: []string{ipamv1.IPClaimFinalizer},
					},
					Spec: ipamv1.IPClaimSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
					},
					Status: ipamv1.IPClaimStatus{
						// Valid allocation AND a leftover transient error. The
						// reconcile must clear the error rather than skip the
						// claim and freeze it.
						Address: &corev1.ObjectReference{
							Name:      "abcpref-192-168-1-11",
							Namespace: "myns",
						},
						ErrorMessage: ptr.To("Exhausted IP Pools"),
					},
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "abcpref-192-168-1-11",
						Namespace:       "myns",
						OwnerReferences: []metav1.OwnerReference{{UID: "stale-claim-uid"}},
					},
					Spec: ipamv1.IPAddressSpec{
						Pool: corev1.ObjectReference{
							Name:      "abc",
							Namespace: "myns",
						},
						Claim: corev1.ObjectReference{
							Name:      "stale-claim",
							Namespace: "myns",
						},
						Address: ipamv1.IPAddressStr("192.168.1.11"),
					},
				},
			},
			expectedNbAllocations:    1,
			expectClearedErrorClaims: []string{"stale-claim"},
		}),
		Entry("Stale error condition on already-allocated capi IPAddressClaim is cleared", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.1.11")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"stale-capi-claim": ipamv1.IPAddressStr("192.168.1.11"),
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "stale-capi-claim",
						UID:        "stale-capi-claim-uid",
						Namespace:  "myns",
						Finalizers: []string{IPAddressClaimFinalizer},
					},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: *capiPoolRef,
					},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{
							Name: "abcpref-192-168-1-11",
						},
						Conditions: []metav1.Condition{
							{
								Type:               capipamv1.IPAddressClaimReadyCondition,
								Status:             metav1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
								Reason:             capipamv1.IPAddressClaimReadyPoolExhaustedReason,
								Message:            "Exhausted IP Pools",
							},
						},
					},
				},
			},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "abcpref-192-168-1-11",
						Namespace:       "myns",
						OwnerReferences: []metav1.OwnerReference{{UID: "stale-capi-claim-uid"}},
					},
					Spec: capipamv1.IPAddressSpec{
						PoolRef: capipamv1.IPPoolReference{
							Name:     "abc",
							APIGroup: APIGroup,
						},
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "stale-capi-claim",
						},
						Address: "192.168.1.11",
					},
				},
			},
			expectedNbAllocations:        1,
			expectClearedErrorCapiClaims: []string{"stale-capi-claim"},
		}),
		// An in-transit claim (recent move label) with a reference to a
		// not-yet-present IPAddress keeps its reference and is not re-allocated.
		// Covers metal3 and CAPI in one pool.
		Entry("Claims with a not-yet-present IPAddress are preserved", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					Prefix:     24,
					Gateway:    (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abc",
						Namespace:         "myns",
						CreationTimestamp: timeNow,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{Name: "abcpref-192-168-0-99", Namespace: "myns"},
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "cabc",
						Namespace:         "myns",
						CreationTimestamp: timeNow,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{Name: "cabcpref-192-168-0-99"},
					},
				},
			},
			expectRequeue:           true,
			expectedNbAllocations:   0,
			expectedAllocations:     map[string]ipamv1.IPAddressStr{},
			expectPreservedM3Refs:   map[string]string{"abc": "abcpref-192-168-0-99"},
			expectPreservedCAPIRefs: map[string]string{"cabc": "cabcpref-192-168-0-99"},
		}),
		// An old move label (past the grace window) must not block recovery of a
		// dangling reference. Covers metal3 and CAPI in one pool.
		Entry("Claims with a deleted IPAddress are re-allocated", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					Prefix:     24,
					Gateway:    (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abc",
						Namespace:         "myns",
						CreationTimestamp: timePast,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{Name: "abcpref-192-168-0-99", Namespace: "myns"},
					},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "cabc",
						Namespace:         "myns",
						CreationTimestamp: timePast,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
					Status: capipamv1.IPAddressClaimStatus{
						AddressRef: capipamv1.IPAddressReference{Name: "abcpref-192-168-0-99"},
					},
				},
			},
			expectedNbAllocations: 2,
		}),
		// The skip compares the stored reference against the live address name.
		// "manual" keeps its non-generated name (reference matches -> preserved,
		// not re-allocated); "stale" points at a wrong name while its live
		// address exists under another name (mismatch -> re-linked).
		Entry("Manually named reference is kept; mismatched reference is re-linked", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{
					"manual": ipamv1.IPAddressStr("192.168.0.11"),
					"stale":  ipamv1.IPAddressStr("192.168.0.12"),
				}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "manual", Namespace: "myns", Finalizers: []string{ipamv1.IPClaimFinalizer}},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{Name: "my-custom-addr", Namespace: "myns"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: "myns", UID: "stale-uid", Finalizers: []string{ipamv1.IPClaimFinalizer}},
					Spec:       ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
					Status: ipamv1.IPClaimStatus{
						Address: &corev1.ObjectReference{Name: "abcpref-192-168-0-99", Namespace: "myns"},
					},
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "my-custom-addr", Namespace: "myns"},
					Spec: ipamv1.IPAddressSpec{
						Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
						Claim:   corev1.ObjectReference{Name: "manual", Namespace: "myns"},
						Address: ipamv1.IPAddressStr("192.168.0.11"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "abcpref-192-168-0-12",
						Namespace:       "myns",
						OwnerReferences: []metav1.OwnerReference{{UID: "stale-uid"}},
					},
					Spec: ipamv1.IPAddressSpec{
						Pool:    corev1.ObjectReference{Name: "abc", Namespace: "myns"},
						Claim:   corev1.ObjectReference{Name: "stale", Namespace: "myns"},
						Address: ipamv1.IPAddressStr("192.168.0.12"),
					},
				},
			},
			expectedNbAllocations: 2,
		}),
		// A recent move label keeps a not-yet-landed claim in transit: skip
		// allocation and requeue. Covers metal3 and CAPI in one pool.
		Entry("Claims being moved are not allocated", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					Prefix:     24,
					Gateway:    (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abc",
						Namespace:         "myns",
						CreationTimestamp: timeNow,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "cabc",
						Namespace:         "myns",
						CreationTimestamp: timeNow,
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
				},
			},
			expectRequeue:         true,
			expectedNbAllocations: 0,
			expectedAllocations:   map[string]ipamv1.IPAddressStr{},
			expectMovingClaims:    []string{"abc", "cabc"},
		}),
		// A same-named pool from another IPAM provider must be ignored.
		Entry("Claim referencing a foreign-provider pool is ignored", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "myns"},
					Spec: capipamv1.IPAddressClaimSpec{
						PoolRef: capipamv1.IPPoolReference{Name: "abc", APIGroup: "ipam.example.com", Kind: "IPPool"},
					},
				},
			},
			expectedNbAllocations: 0,
			expectedAllocations:   map[string]ipamv1.IPAddressStr{},
			expectMovingClaims:    []string{"foreign"},
		}),
		// A terminating claim must have its finalizer removed even with a move
		// label. Covers metal3 and CAPI in one pool.
		Entry("Terminating move-labelled claims have their finalizers removed", testCaseUpdateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{{
						Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
					}},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{Allocations: map[string]ipamv1.IPAddressStr{}},
			},
			ipClaims: []*ipamv1.IPClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "term-claim",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers:        []string{ipamv1.IPClaimFinalizer},
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: "abc", Namespace: "myns"}},
				},
			},
			ipAddressClaims: []*capipamv1.IPAddressClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "cterm-claim",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers:        []string{IPAddressClaimFinalizer},
						Labels:            map[string]string{"clusterctl.cluster.x-k8s.io/move-hierarchy": ""},
					},
					Spec: capipamv1.IPAddressClaimSpec{PoolRef: *capiPoolRef},
				},
			},
			expectedNbAllocations: 0,
			expectedAllocations:   map[string]ipamv1.IPAddressStr{},
			expectDeletedClaims:   []string{"term-claim", "cterm-claim"},
		}),
	)

	type testCaseCreateAddresses struct {
		ipPool               *ipamv1.IPPool
		ipClaim              *ipamv1.IPClaim
		ipAddresses          []*ipamv1.IPAddress
		addresses            map[ipamv1.IPAddressStr]string
		expectRequeue        bool
		expectError          bool
		expectedIPAddresses  []string
		expectedAddresses    map[ipamv1.IPAddressStr]string
		expectedAllocations  map[string]ipamv1.IPAddressStr
		expectedClaimAddress string
	}

	DescribeTable("Test CreateAddresses",
		func(tc testCaseCreateAddresses) {
			objects := make([]client.Object, 0, len(tc.ipAddresses))
			for _, address := range tc.ipAddresses {
				objects = append(objects, address)
			}
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			allocatedMap, err := ipPoolMgr.createAddress(context.TODO(), tc.ipClaim,
				tc.addresses,
			)
			if tc.expectRequeue || tc.expectError {
				Expect(err).To(HaveOccurred())
				if tc.expectRequeue {
					Expect(err).To(BeAssignableToTypeOf(ReconcileError{}))
				} else {
					Expect(err).NotTo(BeAssignableToTypeOf(ReconcileError{}))
				}
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			// get list of IPAddress objects
			addressObjects := ipamv1.IPAddressList{}
			opts := &client.ListOptions{}
			err = c.List(context.TODO(), &addressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			Expect(tc.expectedIPAddresses).To(HaveLen(len(addressObjects.Items)))
			// Iterate over the IPAddress objects to find all indexes and objects
			for _, address := range addressObjects.Items {
				Expect(tc.expectedIPAddresses).To(ContainElement(address.Name))
				// TODO add further testing later
			}
			Expect(tc.ipClaim.Finalizers).To(HaveLen(1))

			// Assert the claim's status reference was linked (or left unlinked) as
			// expected.
			if tc.expectedClaimAddress != "" {
				Expect(tc.ipClaim.Status.Address).NotTo(BeNil(), "expected the claim to be linked to an IPAddress")
				Expect(tc.ipClaim.Status.Address.Name).To(Equal(tc.expectedClaimAddress))
			} else {
				Expect(tc.ipClaim.Status.Address).To(BeNil(), "expected the claim to be left unlinked")
			}

			Expect(allocatedMap).To(Equal(tc.expectedAddresses))
			Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
		},
		Entry("Already exists", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
					UID:  "abc-uid",
				},
			},
			// The IPAddress exists and matches ippool allocation, so createAddress
			// re-links the claim to it without allocating a new one.
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "abcpref-192-168-0-15",
						Namespace:       "myns",
						OwnerReferences: []metav1.OwnerReference{{UID: "abc-uid"}},
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "192.168.0.15",
						Pool:    corev1.ObjectReference{Name: "abc"},
						Claim:   corev1.ObjectReference{Name: "abc"},
					},
				},
			},
			expectedIPAddresses: []string{"abcpref-192-168-0-15"},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			// The claim must be re-linked to the existing IPAddress.
			expectedClaimAddress: "abcpref-192-168-0-15",
		}),
		Entry("Stale allocation, IPAddress missing, returns error", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					// Allocation lingers but its IPAddress object was deleted.
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			// No IPAddress object exists for the allocation -> createAddress must
			// NOT re-stamp a missing IPAddress. It returns the NotFound error so
			// the reconcile retries; the allocation is left untouched (getIndexes
			// clears it on the next loop, then a fresh address is allocated) and
			// no new IPAddress is created here.
			expectError: true,
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedIPAddresses: []string{},
			// Rejected path: the claim must be left unlinked (Status.Address nil).
			expectedClaimAddress: "",
		}),
		Entry("Stale allocation, IPAddress being deleted, don't re-link, requeues", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			// The allocated IPAddress still exists but is terminating
			// (DeletionTimestamp set). createAddress must NOT re-link the claim to a
			// dying IPAddress. Instead it returns a transient ReconcileError so the
			// claim is requeued; once the IPAddress is fully deleted, a later
			// reconcile clears the stale allocation and allocates a fresh address.
			// A finalizer keeps the object present in the fake client despite the
			// DeletionTimestamp.
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abcpref-192-168-0-15",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							ipamv1.IPClaimFinalizer,
						},
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "192.168.0.15",
						Pool:    corev1.ObjectReference{Name: "abc"},
						Claim:   corev1.ObjectReference{Name: "abc"},
					},
				},
			},
			expectRequeue:     true,
			expectedAddresses: map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedIPAddresses: []string{"abcpref-192-168-0-15"},
			// Rejected path: the claim must be left unlinked (Status.Address nil)
			// rather than pointed at the terminating IPAddress.
			expectedClaimAddress: "",
		}),
		Entry("Not allocated yet, pre-allocated", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.15"): "abc",
			},
			expectedIPAddresses:  []string{"abcpref-192-168-0-15"},
			expectedClaimAddress: "abcpref-192-168-0-15",
		}),
		Entry("Not allocated yet", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.11"): "bcd",
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.12"),
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "abc",
				ipamv1.IPAddressStr("192.168.0.11"): "bcd",
			},
			expectedIPAddresses:  []string{"abcpref-192-168-0-12"},
			expectedClaimAddress: "abcpref-192-168-0-12",
		}),
		Entry("Not allocated yet, conflict", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			ipAddresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-0-11",
						Namespace: "myns",
					},
					Spec: ipamv1.IPAddressSpec{
						Address: "192.168.0.11",
						Pool: corev1.ObjectReference{
							Name: "abc",
						},
						Claim: corev1.ObjectReference{
							Name: "bcd",
						},
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			// The conflicting IP is reserved for the rest of the reconcile.
			expectedAddresses:   map[ipamv1.IPAddressStr]string{"192.168.0.11": ""},
			expectedIPAddresses: []string{"abcpref-192-168-0-11"},
			expectRequeue:       true,
		}),
		Entry("Not allocated yet, exhausted pool", testCaseCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.11"): "bcd",
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.11"): "bcd",
			},
			expectedIPAddresses: []string{},
			expectRequeue:       true,
		}),
	)

	type testCaseCapiCreateAddresses struct {
		ipPool               *ipamv1.IPPool
		ipAddressClaim       *capipamv1.IPAddressClaim
		ipAddresses          []*capipamv1.IPAddress
		addresses            map[ipamv1.IPAddressStr]string
		expectRequeue        bool
		expectError          bool
		expectedIPAddresses  []string
		expectedAddresses    map[ipamv1.IPAddressStr]string
		expectedAllocations  map[string]ipamv1.IPAddressStr
		expectedClaimAddress string
	}

	DescribeTable("Test capiCreateAddresses",
		func(tc testCaseCapiCreateAddresses) {
			objects := make([]client.Object, 0, len(tc.ipAddresses))
			for _, address := range tc.ipAddresses {
				objects = append(objects, address)
			}
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			allocatedMap, err := ipPoolMgr.capiCreateAddress(context.TODO(), tc.ipAddressClaim,
				tc.addresses,
			)
			if tc.expectRequeue || tc.expectError {
				Expect(err).To(HaveOccurred())
				if tc.expectRequeue {
					Expect(err).To(BeAssignableToTypeOf(ReconcileError{}))
				} else {
					Expect(err).NotTo(BeAssignableToTypeOf(ReconcileError{}))
				}
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			// get list of IPAddress objects
			addressObjects := capipamv1.IPAddressList{}
			opts := &client.ListOptions{}
			err = c.List(context.TODO(), &addressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			Expect(tc.expectedIPAddresses).To(HaveLen(len(addressObjects.Items)))
			// Iterate over the IPAddress objects to find all indexes and objects
			for _, address := range addressObjects.Items {
				Expect(tc.expectedIPAddresses).To(ContainElement(address.Name))
				// TODO add further testing later
			}

			// Assert the claim's status reference was linked (or left unlinked) as
			// expected.
			if tc.expectedClaimAddress != "" {
				Expect(tc.ipAddressClaim.Status.AddressRef.Name).To(Equal(tc.expectedClaimAddress), "expected the claim to be linked to an IPAddress")
			} else {
				Expect(tc.ipAddressClaim.Status.AddressRef.Name).To(BeEmpty(), "expected the claim to be left unlinked")
			}

			Expect(allocatedMap).To(Equal(tc.expectedAddresses))
			Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
		},
		Entry("Already exists", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": "192.168.0.15",
					},
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
					UID:  "abc-uid",
				},
			},
			// The IPAddress exists and matches ippool allocation, so capiCreateAddress
			// re-links the claim to it without allocating a new one.
			ipAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "abcpref-192-168-0-15",
						Namespace:       "myns",
						OwnerReferences: []metav1.OwnerReference{{UID: "abc-uid"}},
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "192.168.0.15",
						PoolRef:  capipamv1.IPPoolReference{Name: "abc", APIGroup: APIGroup},
						ClaimRef: capipamv1.IPAddressClaimReference{Name: "abc"},
					},
				},
			},
			expectedIPAddresses: []string{"abcpref-192-168-0-15"},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": "192.168.0.15",
			},
			// The claim must be re-linked to the existing IPAddress.
			expectedClaimAddress: "abcpref-192-168-0-15",
		}),
		Entry("Stale allocation, IPAddress missing, returns error", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					// Allocation lingers but its IPAddress object was deleted.
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			// No IPAddress object exists for the allocation -> capiCreateAddress
			// must NOT re-stamp a missing IPAddress. It returns the NotFound error
			// so the reconcile retries; allocation is left untouched and no new
			// IPAddress is created here.
			expectError: true,
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedIPAddresses: []string{},
			// Rejected path: the claim must be left unlinked (AddressRef empty).
			expectedClaimAddress: "",
		}),
		Entry("Stale allocation, IPAddress being deleted, don't re-link, requeues", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"abc": ipamv1.IPAddressStr("192.168.0.15"),
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			// The allocated IPAddress still exists but is terminating
			// (DeletionTimestamp set). capiCreateAddress must NOT re-link the claim to
			// a dying IPAddress. Instead it returns a transient ReconcileError so the
			// claim is requeued; once the IPAddress is fully deleted, a later
			// reconcile clears the stale allocation and allocates a fresh address.
			// A finalizer keeps the object present in the fake client despite the
			// DeletionTimestamp.
			ipAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "abcpref-192-168-0-15",
						Namespace:         "myns",
						DeletionTimestamp: &timeNow,
						Finalizers: []string{
							IPAddressClaimFinalizer,
						},
					},
					Spec: capipamv1.IPAddressSpec{
						Address:  "192.168.0.15",
						PoolRef:  capipamv1.IPPoolReference{Name: "abc", APIGroup: APIGroup},
						ClaimRef: capipamv1.IPAddressClaimReference{Name: "abc"},
					},
				},
			},
			expectRequeue:     true,
			expectedAddresses: map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedIPAddresses: []string{"abcpref-192-168-0-15"},
			// Rejected path: the claim must be left unlinked (AddressRef empty)
			// rather than pointed at the terminating IPAddress.
			expectedClaimAddress: "",
		}),
		Entry("Not allocated yet, pre-allocated", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"abc": "192.168.0.15",
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": ipamv1.IPAddressStr("192.168.0.15"),
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.15"): "abc",
			},
			expectedIPAddresses:  []string{"abcpref-192-168-0-15"},
			expectedClaimAddress: "abcpref-192-168-0-15",
		}),
		Entry("Not allocated yet", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.11": "bcd",
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{
				"abc": "192.168.0.12",
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.12": "abc",
				"192.168.0.11": "bcd",
			},
			expectedIPAddresses:  []string{"abcpref-192-168-0-12"},
			expectedClaimAddress: "abcpref-192-168-0-12",
		}),
		Entry("Not allocated yet, conflict", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			ipAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "abcpref-192-168-0-11",
						Namespace: "myns",
					},
					Spec: capipamv1.IPAddressSpec{
						Address: "192.168.0.11",
						PoolRef: *capiPoolRef,
						ClaimRef: capipamv1.IPAddressClaimReference{
							Name: "bcd",
						},
					},
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			// The conflicting IP is reserved for the rest of the reconcile.
			expectedAddresses:   map[ipamv1.IPAddressStr]string{"192.168.0.11": ""},
			expectedIPAddresses: []string{"abcpref-192-168-0-11"},
			expectRequeue:       true,
		}),
		Entry("Not allocated yet, exhausted pool", testCaseCapiCreateAddresses{
			ipPool: &ipamv1.IPPool{
				ObjectMeta: ipPoolMeta,
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						},
					},
					NamePrefix: "abcpref",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.11": "bcd",
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			expectedAddresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.11": "bcd",
			},
			expectedIPAddresses: []string{},
			expectRequeue:       true,
		}),
	)

	type testCaseAllocateAddress struct {
		ipPool               *ipamv1.IPPool
		ipClaim              *ipamv1.IPClaim
		addresses            map[ipamv1.IPAddressStr]string
		expectedAddress      ipamv1.IPAddressStr
		expectedPrefix       int
		expectedGateway      *ipamv1.IPAddressStr
		expectedDNSServers   []ipamv1.IPAddressStr
		expectError          bool
		expectedErrorMessage *string
	}

	DescribeTable("Test AllocateAddress",
		func(tc testCaseAllocateAddress) {
			ipPoolMgr, err := NewIPPoolManager(nil, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())
			allocatedAddress, prefix, gateway, dnsServers, err := ipPoolMgr.allocateAddress(
				tc.ipClaim, tc.addresses,
			)
			if tc.expectError {
				Expect(err).To(HaveOccurred())
				if tc.expectedErrorMessage != nil {
					Expect(tc.ipClaim.Status.ErrorMessage).NotTo(BeNil())
					Expect(*tc.ipClaim.Status.ErrorMessage).To(Equal(*tc.expectedErrorMessage))
				}
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(tc.expectedAddress))
			Expect(prefix).To(Equal(tc.expectedPrefix))
			Expect(*gateway).To(Equal(*tc.expectedGateway))
			Expect(dnsServers).To(Equal(tc.expectedDNSServers))
		},
		Entry("Empty pools", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectError: true,
		}),
		Entry("One pool, pre-allocated", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.21")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.30")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.21"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.21"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("8.8.4.4"),
			},
			expectedPrefix: 24,
		}),
		Entry("One pool, IPv6 pre-allocated (non-canonical)", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::1")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("2001:db8::a")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("2001:db8::0005"),
					},
					Prefix:  64,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("2001:4860:4860::8888"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("2001:db8::5"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("2001:4860:4860::8888"),
			},
			expectedPrefix: 64,
		}),
		Entry("One pool, pre-allocated, with overrides", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.15"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.15"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("8.8.8.8"),
			},
			expectedPrefix: 26,
		}),
		Entry("One pool, pre-allocated, out of bounds", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.21"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectError: true,
		}),
		Entry("One pool, with start and existing address", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.13"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation present", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.16"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation present but already acquired", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.11",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectError: true,
		}),

		Entry("One pool, with start and existing address, ipAddress annotation present and requested ipAddress in preAllocations with conflicting ipclaim name", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix: 24,
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.15"),
					},
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectError: true,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation present and requested ipAddress in preAllocations with non-conflicting ipclaim name", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix: 24,
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.16"),
					},
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.16"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with subnet and override prefix", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.13"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("8.8.8.8"),
			},
			expectedPrefix: 24,
		}),
		Entry("two pools, with subnet and override prefix in first", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
						{
							Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.1.10/24")),
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.1.11"): "bcde",
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.1.12"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("8.8.4.4"),
			},
			expectedPrefix: 26,
		}),
		Entry("two pools, with subnet and override prefix", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						},
						{
							Subnet:  (*ipamv1.IPSubnetStr)(ptr.To("192.168.1.10/24")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
							DNSServers: []ipamv1.IPAddressStr{
								ipamv1.IPAddressStr("8.8.8.8"),
							},
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
					DNSServers: []ipamv1.IPAddressStr{
						ipamv1.IPAddressStr("8.8.4.4"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.1.11"): "bcde",
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.1.12"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
			expectedDNSServers: []ipamv1.IPAddressStr{
				ipamv1.IPAddressStr("8.8.8.8"),
			},
			expectedPrefix: 24,
		}),
		Entry("Exhausted pools start", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectError: true,
		}),
		Entry("Exhausted pools subnet", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.0.0/30")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "abcd",
				ipamv1.IPAddressStr("192.168.0.2"): "abcd",
				ipamv1.IPAddressStr("192.168.0.3"): "abcd",
			},
			expectError: true,
		}),
		Entry("Invalid ipAddress annotation", testCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "not-a-valid-ip",
					},
				},
			},
			addresses:            map[ipamv1.IPAddressStr]string{},
			expectError:          true,
			expectedErrorMessage: ptr.To(`Invalid ipAddress annotation "not-a-valid-ip": not a valid IP address`),
		}),
	)

	type testCapiCaseAllocateAddress struct {
		ipPool                   *ipamv1.IPPool
		addresses                map[ipamv1.IPAddressStr]string
		ipAddressClaim           *capipamv1.IPAddressClaim
		expectedAddress          ipamv1.IPAddressStr
		expectedPrefix           int32
		expectedGateway          *ipamv1.IPAddressStr
		expectError              bool
		expectedConditionMessage string
	}

	DescribeTable("Test capiAllocateAddress",
		func(tc testCapiCaseAllocateAddress) {
			ipPoolMgr, err := NewIPPoolManager(nil, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())
			allocatedAddress, prefix, gateway, err := ipPoolMgr.capiAllocateAddress(
				tc.ipAddressClaim, tc.addresses,
			)
			if tc.expectError {
				Expect(err).To(HaveOccurred())
				if tc.expectedConditionMessage != "" {
					conditions := tc.ipAddressClaim.GetConditions()
					Expect(conditions).NotTo(BeEmpty())
					Expect(conditions[0].Message).To(Equal(tc.expectedConditionMessage))
					Expect(conditions[0].Status).To(Equal(metav1.ConditionFalse))
				}
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(tc.expectedAddress))
			Expect(prefix).To(Equal(tc.expectedPrefix))
			Expect(*gateway).To(Equal(*tc.expectedGateway))
		},
		Entry("Empty pools", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "abc",
				},
			},
			expectError: true,
		}),
		Entry("One pool, pre-allocated", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
						},
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.21")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.30")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.21"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.21"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, IPv6 pre-allocated (non-canonical)", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::1")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("2001:db8::a")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("2001:db8::0005"),
					},
					Prefix:  64,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("2001:db8::5"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff")),
			expectedPrefix:  64,
		}),
		Entry("One pool, pre-allocated, with overrides", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.15"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.15"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
			expectedPrefix:  26,
		}),
		Entry("One pool, pre-allocated, out of bounds", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  26,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.21"),
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectError: true,
		}),
		Entry("One pool, with start and existing address", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.13"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.16"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation but already acquired", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.12",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectError: true,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation present and requested ipAddress in preAllocations with conflicting ipclaim name", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix: 24,
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.15"),
					},
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectError: true,
		}),
		Entry("One pool, with start and existing address, ipAddress annotation present and requested ipAddress in preAllocations with non-conflicting ipclaim name", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix: 24,
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.16"),
					},
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.16"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("One pool, with subnet and override prefix", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.12"): "bcde",
				ipamv1.IPAddressStr("192.168.0.11"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.0.13"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
			expectedPrefix:  24,
		}),
		Entry("two pools, with subnet and override prefix in first", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:     (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
						},
						{
							Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.1.10/24")),
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.1.11"): "bcde",
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.1.12"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
			expectedPrefix:  26,
		}),
		Entry("two pools, with subnet and override prefix", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						},
						{
							Subnet:  (*ipamv1.IPSubnetStr)(ptr.To("192.168.1.10/24")),
							Prefix:  24,
							Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
						},
					},
					Prefix:  26,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.2.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.1.11"): "bcde",
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectedAddress: ipamv1.IPAddressStr("192.168.1.12"),
			expectedGateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.1.1")),
			expectedPrefix:  24,
		}),
		Entry("Exhausted pools start", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.10"): "abcd",
			},
			expectError: true,
		}),
		Entry("Exhausted pools subnet", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Subnet: (*ipamv1.IPSubnetStr)(ptr.To("192.168.0.0/30")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "abcd",
				ipamv1.IPAddressStr("192.168.0.2"): "abcd",
				ipamv1.IPAddressStr("192.168.0.3"): "abcd",
			},
			expectError: true,
		}),
		Entry("Invalid ipAddress annotation", testCapiCaseAllocateAddress{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					Prefix:  24,
					Gateway: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "not-a-valid-ip",
					},
				},
			},
			addresses:                map[ipamv1.IPAddressStr]string{},
			expectError:              true,
			expectedConditionMessage: `Invalid ipAddress annotation "not-a-valid-ip": not a valid IP address`,
		}),
	)

	// returnsWithin runs f and fails the spec if f has not returned after two
	// seconds. A scan of a large pool can run for hours, so this makes the
	// spec fail instead of hanging the suite.
	returnsWithin := func(f func()) {
		GinkgoHelper()
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			f()
		}()
		Eventually(done).WithTimeout(2 * time.Second).Should(BeClosed())
	}

	type testCaseLargePool struct {
		pools           []ipamv1.Pool
		requestedIP     string
		preAllocatedIP  ipamv1.IPAddressStr
		addresses       map[ipamv1.IPAddressStr]string
		expectedAddress ipamv1.IPAddressStr
		expectedPrefix  int
		expectedMessage string
	}

	subnet64 := []ipamv1.Pool{{Subnet: (*ipamv1.IPSubnetStr)(ptr.To("2001:db8::/64"))}}

	DescribeTable("Test allocateAddress and capiAllocateAddress with a large pool",
		func(tc testCaseLargePool) {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools:  tc.pools,
					Prefix: 64,
				},
			}
			if tc.preAllocatedIP != "" {
				ipPool.Spec.PreAllocations = map[string]ipamv1.IPAddressStr{"TestRef": tc.preAllocatedIP}
			}
			objectMeta := metav1.ObjectMeta{Name: "TestRef"}
			if tc.requestedIP != "" {
				objectMeta.Annotations = map[string]string{IPAddressAnnotation: tc.requestedIP}
			}
			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			ipClaim := &ipamv1.IPClaim{ObjectMeta: objectMeta}
			var address ipamv1.IPAddressStr
			var prefix int
			returnsWithin(func() {
				address, prefix, _, _, err = ipPoolMgr.allocateAddress(ipClaim, tc.addresses)
			})
			if tc.expectedMessage != "" {
				Expect(err).To(HaveOccurred())
				Expect(ipClaim.Status.ErrorMessage).To(HaveValue(Equal(tc.expectedMessage)))
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(address).To(Equal(tc.expectedAddress))
				Expect(prefix).To(Equal(tc.expectedPrefix))
			}

			ipAddressClaim := &capipamv1.IPAddressClaim{ObjectMeta: objectMeta}
			var capiPrefix int32
			returnsWithin(func() {
				address, capiPrefix, _, err = ipPoolMgr.capiAllocateAddress(ipAddressClaim, tc.addresses)
			})
			if tc.expectedMessage != "" {
				Expect(err).To(HaveOccurred())
				Expect(ipAddressClaim.Status.Conditions).To(HaveLen(1))
				Expect(ipAddressClaim.Status.Conditions[0].Message).To(Equal(tc.expectedMessage))
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(address).To(Equal(tc.expectedAddress))
			Expect(int(capiPrefix)).To(Equal(tc.expectedPrefix))
		},
		Entry("/64, requested IP outside the pool", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db9::1",
			expectedMessage: "Exhausted IP Pools",
		}),
		Entry("/64, requested IP taken by another claim", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::5",
			addresses:       map[ipamv1.IPAddressStr]string{"2001:db8::5": "OtherRef"},
			expectedMessage: "Requested IP not available",
		}),
		Entry("/64, free requested IP deep in the pool", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::100:0",
			expectedAddress: "2001:db8::100:0",
			expectedPrefix:  64,
		}),
		Entry("free requested IP in a small pool after a /64", testCaseLargePool{
			pools: []ipamv1.Pool{
				subnet64[0],
				{
					Start:  (*ipamv1.IPAddressStr)(ptr.To("2001:db9::10")),
					End:    (*ipamv1.IPAddressStr)(ptr.To("2001:db9::20")),
					Prefix: 120,
				},
			},
			requestedIP:     "2001:db9::15",
			expectedAddress: "2001:db9::15",
			expectedPrefix:  120,
		}),
		Entry("Start-only IPv6 pool, requested IP outside the pool", testCaseLargePool{
			pools:           []ipamv1.Pool{{Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::1"))}},
			requestedIP:     "2001:db7::1",
			expectedMessage: "Exhausted IP Pools",
		}),
		Entry("IPv4 start and end over the whole address space, requested IP taken", testCaseLargePool{
			pools: []ipamv1.Pool{{
				Start: (*ipamv1.IPAddressStr)(ptr.To("0.0.0.1")),
				End:   (*ipamv1.IPAddressStr)(ptr.To("255.255.255.254")),
			}},
			requestedIP:     "200.0.0.1",
			addresses:       map[ipamv1.IPAddressStr]string{"200.0.0.1": "OtherRef"},
			expectedMessage: "Requested IP not available",
		}),
		Entry("/64, pre-allocation of the network address", testCaseLargePool{
			pools:           subnet64,
			preAllocatedIP:  "2001:db8::",
			expectedMessage: "Pre-allocated IP out of bounds",
		}),
		Entry("/64, pre-allocation deep in the pool", testCaseLargePool{
			pools:           subnet64,
			preAllocatedIP:  "2001:db8:0:0:1:0:0:1",
			expectedAddress: "2001:db8::1:0:0:1",
			expectedPrefix:  64,
		}),
		// In the /64, index i is 2001:db8::1 plus i, so the upper half starts at
		// index 1<<63 - 1, the largest int64.
		Entry("/64, free requested IP at index 1<<63 - 1", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::8000:0:0:0",
			expectedAddress: "2001:db8:0:0:8000::",
			expectedPrefix:  64,
		}),
		Entry("/64, free requested IP at index 1<<63, above the int64 range", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::8000:0:0:1",
			expectedAddress: "2001:db8::8000:0:0:1",
			expectedPrefix:  64,
		}),
		Entry("/64, requested IP in the upper half taken by another claim", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::c000:0:0:5",
			addresses:       map[ipamv1.IPAddressStr]string{"2001:db8::c000:0:0:5": "OtherRef"},
			expectedMessage: "Requested IP not available",
		}),
		Entry("/64, pre-allocation in the upper half", testCaseLargePool{
			pools:           subnet64,
			preAllocatedIP:  "2001:db8::8000:0:0:1",
			expectedAddress: "2001:db8::8000:0:0:1",
			expectedPrefix:  64,
		}),
		Entry("/64, free requested IP at the last address", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8::ffff:ffff:ffff:ffff",
			expectedAddress: "2001:db8::ffff:ffff:ffff:ffff",
			expectedPrefix:  64,
		}),
		Entry("/64, pre-allocation of the last address", testCaseLargePool{
			pools:           subnet64,
			preAllocatedIP:  "2001:db8::ffff:ffff:ffff:ffff",
			expectedAddress: "2001:db8::ffff:ffff:ffff:ffff",
			expectedPrefix:  64,
		}),
		Entry("/64, requested IP right after the last address", testCaseLargePool{
			pools:           subnet64,
			requestedIP:     "2001:db8:0:1::",
			expectedMessage: "Exhausted IP Pools",
		}),
		Entry("start and end, pre-allocation after the end, index above the int64 range", testCaseLargePool{
			pools: []ipamv1.Pool{{
				Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::1")),
				End:   (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff:0:0:0")),
			}},
			preAllocatedIP:  "2001:db8::ffff:0:0:1",
			expectedMessage: "Pre-allocated IP out of bounds",
		}),
		Entry("start and end, free requested IP at the end, index above the int64 range", testCaseLargePool{
			pools: []ipamv1.Pool{{
				Start: (*ipamv1.IPAddressStr)(ptr.To("2001:db8::1")),
				End:   (*ipamv1.IPAddressStr)(ptr.To("2001:db8::ffff:0:0:0")),
			}},
			requestedIP:     "2001:db8::ffff:0:0:0",
			expectedAddress: "2001:db8:0:0:ffff::",
			expectedPrefix:  64,
		}),
	)

	Context("Requested and pre-allocated IP lookup", func() {
		// scanLimit bounds the reference scans below. The pools in this test
		// are small.
		const scanLimit = 1000

		// scanPool is the sequential scan that allocateAddress used for a
		// requested or pre-allocated IP before findIPInPool.
		scanPool := func(m *IPPoolManager, pool ipamv1.Pool, ip ipamv1.IPAddressStr) (ipamv1.IPAddressStr, bool) {
			for index := range scanLimit {
				address, err := ipamv1.GetIPAddress(pool, index)
				if err != nil {
					return "", false
				}
				if m.ipEqual(address, ip) {
					return address, true
				}
			}
			Fail("pool too large for the reference scan")
			return "", false
		}

		// oldAllocate is the pool loop of allocateAddress before findIPInPool.
		// It returns the address and the index of its pool, or the error
		// message of the claim.
		oldAllocate := func(m *IPPoolManager, requestedIP, preAllocatedAddress ipamv1.IPAddressStr,
			ipPreAllocated bool, addresses map[ipamv1.IPAddressStr]string,
		) (ipamv1.IPAddressStr, int, string) {
			isRequestedIPAllocated := false
			for poolIndex, pool := range m.IPPool.Spec.Pools {
				for index := 0; ; index++ {
					if index == scanLimit {
						Fail("pool too large for the reference scan")
					}
					allocatedAddress, err := ipamv1.GetIPAddress(pool, index)
					if err != nil {
						break
					}
					if requestedIP != "" && !m.ipEqual(allocatedAddress, requestedIP) {
						continue
					}
					if requestedIP != "" && m.ipEqual(allocatedAddress, requestedIP) {
						isRequestedIPAllocated = true
					}
					if ipPreAllocated && !m.ipEqual(allocatedAddress, preAllocatedAddress) {
						continue
					}
					if ipPreAllocated {
						return allocatedAddress, poolIndex, ""
					}
					if _, ok := addresses[allocatedAddress]; !ok && allocatedAddress != "" {
						return allocatedAddress, poolIndex, ""
					}
				}
			}
			if requestedIP != "" && isRequestedIPAllocated {
				return "", -1, "Requested IP not available"
			}
			if ipPreAllocated {
				return "", -1, "Pre-allocated IP out of bounds"
			}
			return "", -1, "Exhausted IP Pools"
		}

		// nearbyIPs returns the addresses from 2 before to 40 after the first
		// address of each pool.
		nearbyIPs := func(pools []ipamv1.Pool) []ipamv1.IPAddressStr {
			ips := make([]ipamv1.IPAddressStr, 0, 43*len(pools))
			for _, pool := range pools {
				first, err := ipamv1.GetIPAddress(pool, 0)
				if err != nil {
					continue
				}
				firstInt := new(big.Int).SetBytes(net.ParseIP(string(first)).To16())
				for offset := int64(-2); offset <= 40; offset++ {
					ipInt := new(big.Int).Add(firstInt, big.NewInt(offset))
					if ipInt.Sign() < 0 || ipInt.BitLen() > 128 {
						continue
					}
					ips = append(ips, ipamv1.IPAddressStr(net.IP(ipInt.FillBytes(make([]byte, net.IPv6len))).String()))
				}
			}
			return ips
		}

		ipPtr := func(ip string) *ipamv1.IPAddressStr { return (*ipamv1.IPAddressStr)(ptr.To(ip)) }
		subnetPtr := func(subnet string) *ipamv1.IPSubnetStr { return (*ipamv1.IPSubnetStr)(ptr.To(subnet)) }

		poolSets := [][]ipamv1.Pool{
			// Subnet only, start and end, start inside, below and above the subnet.
			{{Subnet: subnetPtr("10.0.0.0/28")}},
			{{Start: ipPtr("10.0.0.4"), End: ipPtr("10.0.0.9")}},
			{{Start: ipPtr("10.0.0.12"), Subnet: subnetPtr("10.0.0.0/28")}},
			{{Start: ipPtr("10.0.0.12"), Subnet: subnetPtr("10.0.0.16/28")}},
			{{Start: ipPtr("10.0.0.40"), Subnet: subnetPtr("10.0.0.16/28")}},
			{{Start: ipPtr("10.0.0.20"), End: ipPtr("10.0.0.40"), Subnet: subnetPtr("10.0.0.16/28")}},
			{{Subnet: subnetPtr("2001:db8::/124")}},
			{{Start: ipPtr("2001:db8::4"), End: ipPtr("2001:db8::9")}},
			{{Start: ipPtr("2001:db8::c"), Subnet: subnetPtr("2001:db8::/124")}},
			{{Start: ipPtr("2001:db8::c"), Subnet: subnetPtr("2001:db8::10/124")}},
			{{Start: ipPtr("2001:db8::40"), Subnet: subnetPtr("2001:db8::10/124")}},
			// Start only, near the end of the address space.
			{{Start: ipPtr("255.255.255.250")}},
			{{Start: ipPtr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffa")}},
			// A subnet with a host address, a subnet in IPv4-mapped form, an
			// IPv4 start with an IPv6 subnet, and pools that render nothing.
			{{Subnet: subnetPtr("10.0.0.5/28")}},
			{{Subnet: subnetPtr("::ffff:10.0.0.0/124")}},
			{{Start: ipPtr("10.0.0.4"), Subnet: subnetPtr("2001:db8::/124")}},
			{{}, {Start: ipPtr("not-an-ip")}, {Subnet: subnetPtr("10.0.0.0/28")}},
			// Overlapping pools, and pools after a pool that renders nothing.
			{{Start: ipPtr("10.0.0.4"), End: ipPtr("10.0.0.9")}, {Subnet: subnetPtr("10.0.0.0/28")}},
			{{Subnet: subnetPtr("10.0.0.0/28")}, {Start: ipPtr("10.0.0.4"), End: ipPtr("10.0.0.20")}},
			{{Start: ipPtr("10.0.0.12"), Subnet: subnetPtr("10.0.0.16/28")}, {Start: ipPtr("10.0.0.4"), End: ipPtr("10.0.0.9")}},
			{{Start: ipPtr("2001:db8::4"), End: ipPtr("2001:db8::9")}, {Start: ipPtr("2001:db8::4"), End: ipPtr("2001:db8::20")}},
			{{Subnet: subnetPtr("2001:db8::/124")}, {Subnet: subnetPtr("10.0.0.0/28")}},
			// An IPv6 subnet does not contain the IPv4-mapped addresses, so the
			// scan stops there. Without a subnet it goes on.
			{{Start: ipPtr("::fffe:ffff:fffc"), Subnet: subnetPtr("::/64")}},
			{{Start: ipPtr("::fffe:ffff:fffc"), End: ipPtr("::ffff:0.0.0.3")}},
			// Index 0 is outside the subnet, so the scan finds nothing, even
			// though index 1 is "::1".
			{{Start: ipPtr("::"), Subnet: subnetPtr("::1/128")}},
		}

		targets := []ipamv1.IPAddressStr{
			"10.0.0.0", "10.0.0.1", "10.0.0.4", "10.0.0.5", "10.0.0.6", "10.0.0.9", "10.0.0.10",
			"10.0.0.12", "10.0.0.15", "10.0.0.16", "10.0.0.20", "10.0.0.31", "10.0.0.32", "10.0.0.40",
			"192.168.0.1", "::ffff:10.0.0.5", "::ffff:a00:c", "0.0.0.1",
			"255.255.255.249", "255.255.255.250", "255.255.255.255",
			"2001:db8::", "2001:db8::1", "2001:DB8::5", "2001:db8:0:0:0:0:0:9", "2001:db8::f",
			"2001:db8::10", "2001:db8::1c", "2001:db8::20", "2001:db8::40", "2001:db9::1",
			"ffff:ffff:ffff:ffff:ffff:ffff:ffff:fff9", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffa",
			"FFFF:FFFF:FFFF:FFFF:FFFF:FFFF:FFFF:FFFF",
			"::", "::1", "::fffe:ffff:fffd", "::ffff:0:1", "::ffff:0.0.0.3", "::1:0:0:5",
			"not-an-ip",
		}

		type lookupMode struct {
			name         string
			requested    bool
			preAllocated bool
			taken        bool
		}
		modes := []lookupMode{
			{name: "requested", requested: true},
			{name: "requested, taken", requested: true, taken: true},
			{name: "pre-allocated", preAllocated: true},
			{name: "pre-allocated, taken", preAllocated: true, taken: true},
			{name: "requested and pre-allocated", requested: true, preAllocated: true},
			{name: "requested and pre-allocated, taken", requested: true, preAllocated: true, taken: true},
		}

		It("gives the same results as a scan of the pool", func() {
			for setIndex, set := range poolSets {
				pools := append([]ipamv1.Pool{}, set...)
				for i := range pools {
					pools[i].Prefix = 100 + i
				}
				ipPool := &ipamv1.IPPool{Spec: ipamv1.IPPoolSpec{Pools: pools, Prefix: 64}}
				m, err := NewIPPoolManager(nil, ipPool, logr.Discard())
				Expect(err).NotTo(HaveOccurred())

				for _, target := range append(nearbyIPs(pools), targets...) {
					for poolIndex, pool := range pools {
						wantAddress, wantFound := scanPool(m, pool, target)
						gotAddress, gotFound := m.findIPInPool(pool, target)
						Expect(gotFound).To(Equal(wantFound), "pool set %d, pool %d, ip %q", setIndex, poolIndex, target)
						Expect(gotAddress).To(Equal(wantAddress), "pool set %d, pool %d, ip %q", setIndex, poolIndex, target)
					}

					parsed := net.ParseIP(string(target))
					canonical := target
					if parsed != nil {
						canonical = ipamv1.IPAddressStr(parsed.String())
					}
					for _, mode := range modes {
						// An invalid requested IP fails before the pool loop.
						if mode.requested && parsed == nil {
							continue
						}
						description := fmt.Sprintf("pool set %d, ip %q, %s", setIndex, target, mode.name)
						addresses := map[ipamv1.IPAddressStr]string{}
						if mode.taken {
							addresses[canonical] = "OtherRef"
						}
						objectMeta := metav1.ObjectMeta{Name: "TestRef"}
						var requestedIP ipamv1.IPAddressStr
						if mode.requested {
							requestedIP = target
							objectMeta.Annotations = map[string]string{IPAddressAnnotation: string(target)}
						}
						// With a requested IP, spell the pre-allocation the
						// canonical way so that both spellings are used.
						preAllocatedAddress := target
						if mode.requested {
							preAllocatedAddress = canonical
						}
						ipPool.Spec.PreAllocations = nil
						if mode.preAllocated {
							ipPool.Spec.PreAllocations = map[string]ipamv1.IPAddressStr{"TestRef": preAllocatedAddress}
						}
						wantAddress, wantPool, wantMessage := oldAllocate(m, requestedIP, preAllocatedAddress, mode.preAllocated, addresses)

						ipClaim := &ipamv1.IPClaim{ObjectMeta: objectMeta}
						var address ipamv1.IPAddressStr
						var prefix int
						address, prefix, _, _, err = m.allocateAddress(ipClaim, addresses)
						if wantMessage != "" {
							Expect(err).To(HaveOccurred(), description)
							Expect(ipClaim.Status.ErrorMessage).To(HaveValue(Equal(wantMessage)), description)
						} else {
							Expect(err).NotTo(HaveOccurred(), description)
							Expect(address).To(Equal(wantAddress), description)
							Expect(prefix).To(Equal(100+wantPool), description)
						}

						ipAddressClaim := &capipamv1.IPAddressClaim{ObjectMeta: objectMeta}
						var capiPrefix int32
						address, capiPrefix, _, err = m.capiAllocateAddress(ipAddressClaim, addresses)
						if wantMessage != "" {
							Expect(err).To(HaveOccurred(), description)
							Expect(ipAddressClaim.Status.Conditions).To(HaveLen(1), description)
							Expect(ipAddressClaim.Status.Conditions[0].Message).To(Equal(wantMessage), description)
							continue
						}
						Expect(err).NotTo(HaveOccurred(), description)
						Expect(address).To(Equal(wantAddress), description)
						Expect(int(capiPrefix)).To(Equal(100+wantPool), description)
					}
				}
			}
		})
	})

	type testCaseDeleteAddresses struct {
		ipPool              *ipamv1.IPPool
		ipClaim             *ipamv1.IPClaim
		m3addresses         []*ipamv1.IPAddress
		addresses           map[ipamv1.IPAddressStr]string
		expectedAddresses   map[ipamv1.IPAddressStr]string
		expectedAllocations map[string]ipamv1.IPAddressStr
		expectError         bool
	}

	DescribeTable("Test DeleteAddresses",
		func(tc testCaseDeleteAddresses) {
			objects := make([]client.Object, 0, len(tc.m3addresses)+1)
			for _, address := range tc.m3addresses {
				objects = append(objects, address)
			}
			// persistPoolStatus does a live Get+Patch of the IPPool, so the pool
			// must exist in the fake client with a name.
			if tc.ipPool.Name == "" {
				tc.ipPool.Name = testIPPoolName
			}
			objects = append(objects, tc.ipPool)
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithStatusSubresource(tc.ipPool).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			allocatedMap, requeueAfter, err := ipPoolMgr.deleteAddress(context.TODO(), tc.ipClaim, tc.addresses)
			Expect(requeueAfter).To(BeZero())
			if tc.expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}

			// get list of IPAddress objects
			addressObjects := ipamv1.IPAddressList{}
			opts := &client.ListOptions{}
			err = c.List(context.TODO(), &addressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			Expect(addressObjects.Items).To(BeEmpty())

			Expect(tc.ipPool.Status.LastUpdated.IsZero()).To(BeFalse())
			Expect(allocatedMap).To(Equal(tc.expectedAddresses))
			Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
			Expect(tc.ipClaim.Finalizers).To(BeEmpty())
		},
		Entry("Empty IPPool", testCaseDeleteAddresses{
			ipPool: &ipamv1.IPPool{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
		}),
		Entry("No Deletion needed", testCaseDeleteAddresses{
			ipPool: &ipamv1.IPPool{},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{ipamv1.IPAddressStr("192.168.0.1"): "abcd"},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "abcd",
			},
		}),
		Entry("Deletion needed, not found", testCaseDeleteAddresses{
			ipPool: &ipamv1.IPPool{
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Finalizers: []string{
						ipamv1.IPClaimFinalizer,
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
		}),
		Entry("Deletion needed", testCaseDeleteAddresses{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abc",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			},
			ipClaim: &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Finalizers: []string{
						ipamv1.IPClaimFinalizer,
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			m3addresses: []*ipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "abc-192-168-0-1",
					},
				},
			},
		}),
	)

	type testCaseCapiDeleteAddresses struct {
		ipPool              *ipamv1.IPPool
		ipAddressClaim      *capipamv1.IPAddressClaim
		capiAddresses       []*capipamv1.IPAddress
		addresses           map[ipamv1.IPAddressStr]string
		expectedAddresses   map[ipamv1.IPAddressStr]string
		expectedAllocations map[string]ipamv1.IPAddressStr
		expectError         bool
	}

	DescribeTable("Test capiDeleteAddresses",
		func(tc testCaseCapiDeleteAddresses) {
			objects := make([]client.Object, 0, len(tc.capiAddresses)+1)
			for _, address := range tc.capiAddresses {
				objects = append(objects, address)
			}
			// persistPoolStatus does a live Get+Patch of the IPPool, so the pool
			// must exist in the fake client with a name.
			if tc.ipPool.Name == "" {
				tc.ipPool.Name = testIPPoolName
			}
			objects = append(objects, tc.ipPool)
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).WithStatusSubresource(tc.ipPool).WithObjects(objects...).Build()
			ipPoolMgr, err := NewIPPoolManager(c, tc.ipPool,
				logr.Discard(),
			)
			Expect(err).NotTo(HaveOccurred())

			allocatedMap, requeueAfter, err := ipPoolMgr.capiDeleteAddress(context.TODO(), tc.ipAddressClaim, tc.addresses)
			Expect(requeueAfter).To(BeZero())
			if tc.expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}

			// get list of IPAddress objects
			addressObjects := capipamv1.IPAddressList{}
			opts := &client.ListOptions{}
			err = c.List(context.TODO(), &addressObjects, opts)
			Expect(err).NotTo(HaveOccurred())

			Expect(addressObjects.Items).To(BeEmpty())

			Expect(tc.ipPool.Status.LastUpdated.IsZero()).To(BeFalse())
			Expect(allocatedMap).To(Equal(tc.expectedAddresses))
			Expect(tc.ipPool.Status.Allocations).To(Equal(tc.expectedAllocations))
			Expect(tc.ipAddressClaim.Finalizers).To(BeEmpty())
		},
		Entry("Empty IPPool", testCaseCapiDeleteAddresses{
			ipPool: &ipamv1.IPPool{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
		}),
		Entry("No Deletion needed", testCaseCapiDeleteAddresses{
			ipPool: &ipamv1.IPPool{},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			},
			expectedAddresses: map[ipamv1.IPAddressStr]string{"192.168.0.1": "abcd"},
			addresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.1": "abcd",
			},
		}),
		Entry("Deletion needed, not found", testCaseCapiDeleteAddresses{
			ipPool: &ipamv1.IPPool{
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": "192.168.0.1",
					},
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Finalizers: []string{
						IPAddressClaimFinalizer,
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.1": "TestRef",
			},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
		}),
		Entry("Deletion needed", testCaseCapiDeleteAddresses{
			ipPool: &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					NamePrefix: "abc",
				},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": "192.168.0.1",
					},
				},
			},
			ipAddressClaim: &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Finalizers: []string{
						IPAddressClaimFinalizer,
					},
				},
			},
			addresses: map[ipamv1.IPAddressStr]string{
				"192.168.0.1": "TestRef",
			},
			expectedAddresses:   map[ipamv1.IPAddressStr]string{},
			expectedAllocations: map[string]ipamv1.IPAddressStr{},
			capiAddresses: []*capipamv1.IPAddress{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "abc-192-168-0-1",
					},
				},
			},
		}),
	)

	Context("deleteAddress write ordering", func() {

		It("persists the IPPool allocation removal before removing the claim finalizer", func() {
			ipPool := &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testIPPoolName,
					Namespace: "myns",
				},
				Spec: ipamv1.IPPoolSpec{NamePrefix: "abc"},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "TestRef",
					Namespace:  "myns",
					Finalizers: []string{ipamv1.IPClaimFinalizer},
				},
				Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: testIPPoolName}},
			}
			ipAddress := &ipamv1.IPAddress{
				ObjectMeta: metav1.ObjectMeta{Name: "abc-192-168-0-1", Namespace: "myns"},
			}

			var writeOrder []string
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
				WithStatusSubresource(ipPool).
				WithObjects(ipPool, ipClaim, ipAddress).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*ipamv1.IPPool); ok && subResourceName == statusSubResource {
							writeOrder = append(writeOrder, "ippool-patch")
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
					Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if claim, ok := obj.(*ipamv1.IPClaim); ok && !Contains(claim.Finalizers, ipamv1.IPClaimFinalizer) {
							writeOrder = append(writeOrder, "ipclaim-finalizer-removed")
						}
						return cl.Update(ctx, obj, opts...)
					},
				}).Build()

			ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, err = ipPoolMgr.deleteAddress(context.TODO(), ipClaim, map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			})
			Expect(err).NotTo(HaveOccurred())

			// The pool patch must be recorded before the finalizer removal.
			Expect(writeOrder).To(Equal([]string{"ippool-patch", "ipclaim-finalizer-removed"}))

			// The persisted pool no longer records the allocation.
			persistedPool := &ipamv1.IPPool{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipPool), persistedPool)).To(Succeed())
			Expect(persistedPool.Status.Allocations).NotTo(HaveKey("TestRef"))

			// The persisted claim no longer has the finalizer.
			persistedClaim := &ipamv1.IPClaim{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), persistedClaim)).To(Succeed())
			Expect(persistedClaim.Finalizers).NotTo(ContainElement(ipamv1.IPClaimFinalizer))
		})

		It("preserves allocations added concurrently by another reconciler", func() {
			// The manager's in-memory snapshot only knows about its own claim.
			ipPool := &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testIPPoolName,
					Namespace: "myns",
				},
				Spec: ipamv1.IPPoolSpec{NamePrefix: "abc"},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "TestRef",
					Namespace:  "myns",
					Finalizers: []string{ipamv1.IPClaimFinalizer},
				},
				Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: testIPPoolName}},
			}
			ipAddress := &ipamv1.IPAddress{
				ObjectMeta: metav1.ObjectMeta{Name: "abc-192-168-0-1", Namespace: "myns"},
			}

			// The live pool in the cluster additionally has an allocation added by
			// a concurrent reconciler ("OtherRef") that the manager's stale
			// snapshot never saw. deleteAddress fetches the live pool, so its
			// patch must not clobber this key.
			livePool := ipPool.DeepCopy()
			livePool.Status.Allocations["OtherRef"] = ipamv1.IPAddressStr("192.168.0.2")

			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
				WithStatusSubresource(livePool).
				WithObjects(livePool, ipClaim, ipAddress).Build()

			ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, err = ipPoolMgr.deleteAddress(context.TODO(), ipClaim, map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			})
			Expect(err).NotTo(HaveOccurred())

			persistedPool := &ipamv1.IPPool{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipPool), persistedPool)).To(Succeed())
			// Our own allocation was removed.
			Expect(persistedPool.Status.Allocations).NotTo(HaveKey("TestRef"))
			// The concurrently-added allocation must be preserved (not clobbered
			// by our patch, which must only touch our own key).
			Expect(persistedPool.Status.Allocations).To(HaveKeyWithValue("OtherRef", ipamv1.IPAddressStr("192.168.0.2")))
		})

		It("does not remove the claim finalizer when persisting the IPPool fails", func() {
			ipPool := &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testIPPoolName,
					Namespace: "myns",
				},
				Spec: ipamv1.IPPoolSpec{NamePrefix: "abc"},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "TestRef",
					Namespace:  "myns",
					Finalizers: []string{ipamv1.IPClaimFinalizer},
				},
				Spec: ipamv1.IPClaimSpec{Pool: corev1.ObjectReference{Name: testIPPoolName}},
			}
			ipAddress := &ipamv1.IPAddress{
				ObjectMeta: metav1.ObjectMeta{Name: "abc-192-168-0-1", Namespace: "myns"},
			}

			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
				WithStatusSubresource(ipPool).
				WithObjects(ipPool, ipClaim, ipAddress).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*ipamv1.IPPool); ok && subResourceName == statusSubResource {
							return errors.New("simulated IPPool patch failure")
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, err = ipPoolMgr.deleteAddress(context.TODO(), ipClaim, map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			})
			Expect(err).To(HaveOccurred())

			// Because the pool patch failed, the finalizer must still be on the
			// persisted claim so cleanup can be retried.
			persistedClaim := &ipamv1.IPClaim{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipClaim), persistedClaim)).To(Succeed())
			Expect(persistedClaim.Finalizers).To(ContainElement(ipamv1.IPClaimFinalizer))
		})
	})

	Context("capiDeleteAddress write ordering", func() {
		newPoolAndClaim := func() (*ipamv1.IPPool, *capipamv1.IPAddressClaim) {
			ipPool := &ipamv1.IPPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testIPPoolName,
					Namespace: "myns",
				},
				Spec: ipamv1.IPPoolSpec{NamePrefix: "abc"},
				Status: ipamv1.IPPoolStatus{
					Allocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.1"),
					},
				},
			}
			ipAddressClaim := &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "TestRef",
					Namespace:  "myns",
					Finalizers: []string{IPAddressClaimFinalizer},
				},
				Spec: capipamv1.IPAddressClaimSpec{PoolRef: capipamv1.IPPoolReference{Name: testIPPoolName}},
			}
			return ipPool, ipAddressClaim
		}

		It("persists the IPPool allocation removal before removing the claim finalizer", func() {
			ipPool, ipAddressClaim := newPoolAndClaim()
			ipAddress := &capipamv1.IPAddress{
				ObjectMeta: metav1.ObjectMeta{Name: "abc-192-168-0-1", Namespace: "myns"},
			}

			var writeOrder []string
			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
				WithStatusSubresource(ipPool).
				WithObjects(ipPool, ipAddressClaim, ipAddress).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*ipamv1.IPPool); ok && subResourceName == statusSubResource {
							writeOrder = append(writeOrder, "ippool-patch")
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
					Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if claim, ok := obj.(*capipamv1.IPAddressClaim); ok && !Contains(claim.Finalizers, IPAddressClaimFinalizer) {
							writeOrder = append(writeOrder, "ipaddressclaim-finalizer-removed")
						}
						return cl.Update(ctx, obj, opts...)
					},
				}).Build()

			ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, err = ipPoolMgr.capiDeleteAddress(context.TODO(), ipAddressClaim, map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(writeOrder).To(Equal([]string{"ippool-patch", "ipaddressclaim-finalizer-removed"}))

			persistedPool := &ipamv1.IPPool{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipPool), persistedPool)).To(Succeed())
			Expect(persistedPool.Status.Allocations).NotTo(HaveKey("TestRef"))

			persistedClaim := &capipamv1.IPAddressClaim{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddressClaim), persistedClaim)).To(Succeed())
			Expect(persistedClaim.Finalizers).NotTo(ContainElement(IPAddressClaimFinalizer))
		})

		It("does not remove the claim finalizer when persisting the IPPool fails", func() {
			ipPool, ipAddressClaim := newPoolAndClaim()
			ipAddress := &capipamv1.IPAddress{
				ObjectMeta: metav1.ObjectMeta{Name: "abc-192-168-0-1", Namespace: "myns"},
			}

			c := fakeclient.NewClientBuilder().WithScheme(setupScheme()).
				WithStatusSubresource(ipPool).
				WithObjects(ipPool, ipAddressClaim, ipAddress).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*ipamv1.IPPool); ok && subResourceName == statusSubResource {
							return errors.New("simulated IPPool patch failure")
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			ipPoolMgr, err := NewIPPoolManager(c, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, err = ipPoolMgr.capiDeleteAddress(context.TODO(), ipAddressClaim, map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.1"): "TestRef",
			})
			Expect(err).To(HaveOccurred())

			persistedClaim := &capipamv1.IPAddressClaim{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(ipAddressClaim), persistedClaim)).To(Succeed())
			Expect(persistedClaim.Finalizers).To(ContainElement(IPAddressClaimFinalizer))
		})
	})

	// Helper to check if an IP is within a range.
	// Uses lexicographic byte comparison so ranges that cross octet
	// boundaries (e.g., 192.168.0.10 - 192.168.2.20) are handled correctly.
	isIPInRange := func(ipStr ipamv1.IPAddressStr, startStr, endStr string) bool {
		ip := net.ParseIP(string(ipStr))
		start := net.ParseIP(startStr)
		end := net.ParseIP(endStr)
		if ip == nil || start == nil || end == nil {
			return false
		}
		ip = ip.To16()
		start = start.To16()
		end = end.To16()
		return bytes.Compare(ip, start) >= 0 && bytes.Compare(ip, end) <= 0
	}

	Context("isIPInRange helper", func() {
		It("should handle ranges that cross byte boundaries", func() {
			// 192.168.1.5 is inside [192.168.0.10, 192.168.2.20] but a naive
			// per-byte comparison would reject it because byte 3 (5) is less
			// than the start byte 3 (10).
			Expect(isIPInRange("192.168.1.5", "192.168.0.10", "192.168.2.20")).To(BeTrue(),
				"192.168.1.5 should be within 192.168.0.10-192.168.2.20")
		})
		It("should include the boundary IPs", func() {
			Expect(isIPInRange("192.168.0.10", "192.168.0.10", "192.168.0.20")).To(BeTrue())
			Expect(isIPInRange("192.168.0.20", "192.168.0.10", "192.168.0.20")).To(BeTrue())
		})
		It("should reject IPs outside the range", func() {
			Expect(isIPInRange("192.168.0.9", "192.168.0.10", "192.168.0.20")).To(BeFalse())
			Expect(isIPInRange("192.168.0.21", "192.168.0.10", "192.168.0.20")).To(BeFalse())
		})
	})

	Context("Random allocation strategy", func() {
		It("should allocate an IP within pool range", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, prefix, gateway, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(isIPInRange(allocatedAddress, "192.168.0.10", "192.168.0.20")).To(BeTrue(),
				fmt.Sprintf("allocated IP %s should be in range 192.168.0.10-192.168.0.20", allocatedAddress))
			Expect(prefix).To(Equal(24))
			Expect(*gateway).To(Equal(ipamv1.IPAddressStr("192.168.0.1")))
		})

		It("should allocate the last remaining IP in a nearly full pool", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.14")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			}
			// All IPs except .12 are taken
			addresses := map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.10"): "a",
				ipamv1.IPAddressStr("192.168.0.11"): "b",
				ipamv1.IPAddressStr("192.168.0.13"): "d",
				ipamv1.IPAddressStr("192.168.0.14"): "e",
			}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(ipamv1.IPAddressStr("192.168.0.12")))
		})

		It("should return error when pool is exhausted", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.12")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{
				ipamv1.IPAddressStr("192.168.0.10"): "a",
				ipamv1.IPAddressStr("192.168.0.11"): "b",
				ipamv1.IPAddressStr("192.168.0.12"): "c",
			}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			_, _, _, _, err = ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).To(HaveOccurred())
		})

		It("should respect PreAllocations even with random strategy", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					PreAllocations: map[string]ipamv1.IPAddressStr{
						"TestRef": ipamv1.IPAddressStr("192.168.0.15"),
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(ipamv1.IPAddressStr("192.168.0.15")))
		})

		It("should respect requestedIP annotation even with random strategy", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
					Annotations: map[string]string{
						IPAddressAnnotation: "192.168.0.16",
					},
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(ipamv1.IPAddressStr("192.168.0.16")))
		})

		It("should not allocate duplicate IPs with random strategy", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}

			addresses := map[ipamv1.IPAddressStr]string{}
			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			// Allocate all 11 IPs and verify no duplicates
			for i := range 11 {
				ipClaim := &ipamv1.IPClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("TestRef-%d", i),
					},
				}
				allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
				Expect(err).NotTo(HaveOccurred())
				Expect(addresses).NotTo(HaveKey(allocatedAddress), fmt.Sprintf("duplicate IP allocated: %s", allocatedAddress))
				addresses[allocatedAddress] = ipClaim.Name
			}
			Expect(addresses).To(HaveLen(11))
		})

		It("should select the only available IP when others are already allocated", func() {
			// Pool of 3 IPs (.10, .11, .12) with .10 and .12 already allocated.
			// Random selection must deterministically return the only remaining IP (.11),
			// which proves the available-set computation works regardless of randomness.
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.12")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{
				"192.168.0.10": "claim-a",
				"192.168.0.12": "claim-c",
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-b"},
			}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocatedAddress).To(Equal(ipamv1.IPAddressStr("192.168.0.11")))
		})

		It("should error with exhausted IP pools when no IP is available", func() {
			// All IPs in the pool are already allocated; the random branch must
			// surface "exhausted IP pools" rather than returning a duplicate.
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.11")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{
				"192.168.0.10": "claim-a",
				"192.168.0.11": "claim-b",
			}
			ipClaim := &ipamv1.IPClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-c"},
			}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, _, _, _, err := ipPoolMgr.allocateAddress(ipClaim, addresses)
			Expect(err).To(MatchError(ContainSubstring("exhausted IP pools")))
			var re ReconcileError
			Expect(errors.As(err, &re)).To(BeTrue())
			Expect(re.IsTransient()).To(BeTrue())
			Expect(allocatedAddress).To(Equal(ipamv1.IPAddressStr("")))
			Expect(ipClaim.Status.ErrorMessage).To(Equal(ptr.To("Exhausted IP Pools")))
		})

		It("capi: repeated exhaustion must not touch LastTransitionTime of the Ready condition", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
						},
					},
				},
			}
			oldTransitionTime := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			ipAddressClaim := &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-b"},
				Status: capipamv1.IPAddressClaimStatus{
					Conditions: []metav1.Condition{{
						Type:               capipamv1.IPAddressClaimReadyCondition,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: oldTransitionTime,
						Reason:             capipamv1.IPAddressClaimReadyPoolExhaustedReason,
						Message:            "Exhausted IP Pools",
					}},
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{"192.168.0.10": "claim-a"}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			before := ipAddressClaim.DeepCopy()
			_, _, _, err = ipPoolMgr.capiAllocateAddress(ipAddressClaim, addresses)
			Expect(err).To(HaveOccurred())
			Expect(ipAddressClaim.Status.Conditions).To(HaveLen(1))
			Expect(ipAddressClaim.Status.Conditions[0].LastTransitionTime).To(Equal(oldTransitionTime))
			// No status diff means the deferred patch writes nothing and the
			// IPAddressClaim watch does not re-enqueue the pool.
			Expect(ipAddressClaim.Status).To(Equal(before.Status))
		})

		It("anyErrorInExistingClaim finds the Ready condition at any index", func() {
			claim := capipamv1.IPAddressClaim{
				Status: capipamv1.IPAddressClaimStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Other",
							Status: metav1.ConditionTrue,
							Reason: "Whatever",
						},
						{
							Type:   capipamv1.IPAddressClaimReadyCondition,
							Status: metav1.ConditionFalse,
							Reason: capipamv1.IPAddressClaimReadyPoolExhaustedReason,
						},
					},
				},
			}
			Expect(anyErrorInExistingClaim(claim)).To(BeTrue())

			claim.Status.Conditions[1].Reason = capipamv1.IPAddressClaimReadyAllocationFailedReason
			Expect(anyErrorInExistingClaim(claim)).To(BeTrue())

			// A failure-looking reason on a non-Ready condition is ignored.
			claim.Status.Conditions[0].Reason = capipamv1.IPAddressClaimReadyAllocationFailedReason
			claim.Status.Conditions[1].Status = metav1.ConditionTrue
			claim.Status.Conditions[1].Reason = ""
			Expect(anyErrorInExistingClaim(claim)).To(BeFalse())

			Expect(anyErrorInExistingClaim(capipamv1.IPAddressClaim{})).To(BeFalse())
		})
		It("capi: should allocate an IP within pool range with random strategy", func() {
			ipPool := &ipamv1.IPPool{
				Spec: ipamv1.IPPoolSpec{
					Pools: []ipamv1.Pool{
						{
							Start: (*ipamv1.IPAddressStr)(ptr.To("192.168.0.10")),
							End:   (*ipamv1.IPAddressStr)(ptr.To("192.168.0.20")),
						},
					},
					AllocationStrategy: ipamv1.AllocationStrategyRandom,
					Prefix:             24,
					Gateway:            (*ipamv1.IPAddressStr)(ptr.To("192.168.0.1")),
				},
			}
			ipAddressClaim := &capipamv1.IPAddressClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "TestRef",
				},
				Spec: capipamv1.IPAddressClaimSpec{
					PoolRef: capipamv1.IPPoolReference{
						Name: "abc",
					},
				},
			}
			addresses := map[ipamv1.IPAddressStr]string{}

			ipPoolMgr, err := NewIPPoolManager(nil, ipPool, logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			allocatedAddress, prefix, gateway, err := ipPoolMgr.capiAllocateAddress(ipAddressClaim, addresses)
			Expect(err).NotTo(HaveOccurred())
			Expect(isIPInRange(allocatedAddress, "192.168.0.10", "192.168.0.20")).To(BeTrue(),
				fmt.Sprintf("allocated IP %s should be in range 192.168.0.10-192.168.0.20", allocatedAddress))
			Expect(prefix).To(Equal(int32(24)))
			Expect(*gateway).To(Equal(ipamv1.IPAddressStr("192.168.0.1")))
		})
	})

})
