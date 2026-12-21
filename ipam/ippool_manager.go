/*
Copyright 2020 The Kubernetes Authors.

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
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"net"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ipamv1 "github.com/metal3-io/ip-address-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	APIGroup = "ipam.metal3.io"
)

const (
	IPAddressClaimFinalizer = "ipam.metal3.io/ipaddressclaim"
	IPAddressFinalizer      = "ipam.metal3.io/ipaddress"
	IPAddressAnnotation     = "ipAddress"

	// requeueAfterIPAddressDeletion is how long to wait before requeuing a claim
	// whose allocated IPAddress is being deleted. The claim cannot be re-linked to
	// a terminating IPAddress, so we wait for the deletion to complete and retry.
	requeueAfterIPAddressDeletion = 5 * time.Second
	requeueAfterPoolExhausted     = 15 * time.Second
	requeueAfterNoFreeIP          = 15 * time.Second

	// in the log framework level 4 is the debug level, logs with this
	// logging level are only visible if the debug output is enabled.
	dbgLvl = 4
)

// minRequeue returns the smaller of two requeue durations. A zero duration
// means "no requeue", so it is ignored if the other duration is not zero.
func minRequeue(a, b time.Duration) time.Duration {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

// reserveIP atomically reserves ip for claimName in IPPool.Status.Reservations,
// before the IPAddress object for it is created. Status().Update calls are
// always rejected by the apiserver if the resourceVersion is stale, so a
// concurrent reservation of the same ip by a claim of the other kind (metal3
// vs CAPI) is caught here even when the informer cache has not yet observed
// that other claim's IPAddress object. It returns false, nil if ip is already
// reserved by a different claim, so the caller can pick another candidate.
func (m *IPPoolManager) reserveIP(ctx context.Context, ip ipamv1.IPAddressStr, claimName string) (bool, error) {
	var reserved bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := &ipamv1.IPPool{}
		key := client.ObjectKey{Name: m.IPPool.Name, Namespace: m.IPPool.Namespace}
		if err := m.client.Get(ctx, key, obj); err != nil {
			return err
		}
		if existing, ok := obj.Status.Reservations[ip]; ok {
			reserved = existing == claimName
			return nil
		}
		if obj.Status.Reservations == nil {
			obj.Status.Reservations = make(map[ipamv1.IPAddressStr]string)
		}
		obj.Status.Reservations[ip] = claimName
		if err := m.client.Status().Update(ctx, obj); err != nil {
			return err
		}
		reserved = true
		return nil
	})
	return reserved, err
}

// hasFixedIPRequest returns true if claimName must get one specific IP (a
// preallocation or a requested-IP annotation), so a lost reservation race
// cannot be worked around by picking a different candidate.
func (m *IPPoolManager) hasFixedIPRequest(claimName string, annotations map[string]string) bool {
	if annotations[IPAddressAnnotation] != "" {
		return true
	}
	_, ok := m.IPPool.Spec.PreAllocations[claimName]
	return ok
}

// IPPoolManagerInterface is an interface for a IPPoolManager.
type IPPoolManagerInterface interface {
	SetFinalizer()
	UnsetFinalizer()
	SetClusterOwnerRef(*clusterv1.Cluster) error
	UpdateAddresses(context.Context) (int, time.Duration, error)
}

// IPPoolManager is responsible for performing machine reconciliation.
type IPPoolManager struct {
	client client.Client
	IPPool *ipamv1.IPPool
	Log    logr.Logger
}

// NewIPPoolManager returns a new helper for managing a ipPool object.
func NewIPPoolManager(client client.Client, ipPool *ipamv1.IPPool, ipPoolLog logr.Logger) (*IPPoolManager, error) {
	return &IPPoolManager{
		client: client,
		IPPool: ipPool,
		Log:    ipPoolLog,
	}, nil
}

// SetFinalizer sets finalizer.
func (m *IPPoolManager) SetFinalizer() {
	// If the Metal3Machine doesn't have finalizer, add it.
	if !Contains(m.IPPool.Finalizers, ipamv1.IPPoolFinalizer) {
		m.IPPool.Finalizers = append(m.IPPool.Finalizers,
			ipamv1.IPPoolFinalizer,
		)
	}
}

// UnsetFinalizer unsets finalizer.
func (m *IPPoolManager) UnsetFinalizer() {
	// Remove the finalizer.
	m.IPPool.Finalizers = Filter(m.IPPool.Finalizers,
		ipamv1.IPPoolFinalizer,
	)
}

// ipEqual compares two IP addresses by their parsed values to handle non-canonical
// IPv6 formats (e.g., ::0005 vs ::5). Returns false if either address fails to parse,
// logging a warning to aid in diagnosing configuration issues.
func (m *IPPoolManager) ipEqual(a, b ipamv1.IPAddressStr) bool {
	ipA := net.ParseIP(string(a))
	ipB := net.ParseIP(string(b))
	if ipA == nil {
		if a != "" {
			m.Log.Info("Failed to parse IP address", "address", a)
		}
		return false
	}
	if ipB == nil {
		if b != "" {
			m.Log.Info("Failed to parse IP address", "address", b)
		}
		return false
	}
	return ipA.Equal(ipB)
}

func (m *IPPoolManager) SetClusterOwnerRef(cluster *clusterv1.Cluster) error {
	if cluster == nil {
		return errors.New("missing cluster")
	}
	// Verify that the owner reference is there, if not add it and update object,
	// if error requeue.
	_, err := findOwnerRefFromList(m.IPPool.OwnerReferences,
		cluster.TypeMeta, cluster.ObjectMeta)
	if err != nil {
		if ok := errors.As(err, &errNotFound); !ok {
			return err
		}
		m.IPPool.OwnerReferences, err = setOwnerRefInList(
			m.IPPool.OwnerReferences, false, cluster.TypeMeta,
			cluster.ObjectMeta,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// RecreateStatus recreates the status if empty.
func (m *IPPoolManager) getIndexes(ctx context.Context) (map[ipamv1.IPAddressStr]string, error) {
	m.Log.Info("Fetching IPAddress objects")

	// start from empty maps
	if m.IPPool.Status.Allocations == nil {
		m.IPPool.Status.Allocations = make(map[string]ipamv1.IPAddressStr)
	}
	updatedAllocations := make(map[string]ipamv1.IPAddressStr)

	addresses := make(map[ipamv1.IPAddressStr]string)

	// After addresses map is populated, we consider that there are still addresses in use.
	// However, when IPPool.Spec.PreAllocations is given, it can still hold addresses even
	// though they are already deleted. This consideration should be valid only when
	// IPPool does not have DeletionTimestamp set.
	if m.IPPool.DeletionTimestamp.IsZero() {
		for _, address := range m.IPPool.Spec.PreAllocations {
			addresses[address] = ""
		}
	}

	// get list of IPAddress objects
	addressObjects := ipamv1.IPAddressList{}
	// without this ListOption, all namespaces would be including in the listing
	opts := &client.ListOptions{
		Namespace: m.IPPool.Namespace,
	}

	err := m.client.List(ctx, &addressObjects, opts)
	if err != nil {
		return addresses, err
	}

	// Iterate over the IPAddress objects to find all addresses and objects
	for _, addressObject := range addressObjects.Items {
		// If IPPool does not point to this object, discard
		if addressObject.Spec.Pool.Name == "" {
			continue
		}
		if addressObject.Spec.Pool.Name != m.IPPool.Name {
			continue
		}

		// Get the claim Name, if unset use empty string, to still record the
		// index being used, to avoid conflicts
		claimName := ""
		if addressObject.Spec.Claim.Name != "" {
			claimName = addressObject.Spec.Claim.Name
		}
		updatedAllocations[claimName] = addressObject.Spec.Address
		addresses[addressObject.Spec.Address] = claimName
		// Adopt this IP into Reservations if not already tracked. Never
		// overwrite an existing entry: it may have just been reserved by
		// reserveIP for a claim whose IPAddress is not in this list yet.
		if m.IPPool.Status.Reservations == nil {
			m.IPPool.Status.Reservations = make(map[ipamv1.IPAddressStr]string)
		}
		if _, ok := m.IPPool.Status.Reservations[addressObject.Spec.Address]; !ok {
			m.IPPool.Status.Reservations[addressObject.Spec.Address] = claimName
		}
	}

	// get list of IPAddress objects for cluster.x-k8s.io addresses
	capiAddressObjects := capipamv1.IPAddressList{}
	err = m.client.List(ctx, &capiAddressObjects, opts)
	if err != nil {
		return addresses, err
	}

	// Iterate over the IPAddress objects to find all addresses and objects
	for _, addressObject := range capiAddressObjects.Items {
		// If IPPool does not point to this object, discard
		if addressObject.Spec.PoolRef.Name == "" {
			continue
		}
		if addressObject.Spec.PoolRef.Name != m.IPPool.Name {
			continue
		}

		// Get the claim Name, if unset use empty string, to still record the
		// index being used, to avoid conflicts
		claimName := ""
		if addressObject.Spec.ClaimRef.Name != "" {
			claimName = addressObject.Spec.ClaimRef.Name
		}
		updatedAllocations[claimName] = ipamv1.IPAddressStr(addressObject.Spec.Address)
		addresses[ipamv1.IPAddressStr(addressObject.Spec.Address)] = claimName
		// Adopt this IP into Reservations if not already tracked, see above.
		if m.IPPool.Status.Reservations == nil {
			m.IPPool.Status.Reservations = make(map[ipamv1.IPAddressStr]string)
		}
		if _, ok := m.IPPool.Status.Reservations[ipamv1.IPAddressStr(addressObject.Spec.Address)]; !ok {
			m.IPPool.Status.Reservations[ipamv1.IPAddressStr(addressObject.Spec.Address)] = claimName
		}
	}

	if !reflect.DeepEqual(updatedAllocations, m.IPPool.Status.Allocations) {
		m.IPPool.Status.Allocations = updatedAllocations
		m.updateStatusTimestamp()
	}

	return addresses, nil
}

func (m *IPPoolManager) updateStatusTimestamp() {
	now := metav1.Now()
	m.IPPool.Status.LastUpdated = &now
}

// UpdateAddresses manages the claims and creates or deletes IPAddress accordingly.
// It returns the number of current allocations. Current allocation include
// both capi and metal3 type ipaddress objects.
//
// The used addresses are read one time and the same map goes to the Metal3 and
// the CAPI pass. Thus the CAPI pass sees the addresses that the Metal3 pass
// allocated in this reconcile, also when the cache does not show the new
// IPAddress objects yet.
//
// The returned duration is not zero when a claim waits for an expected state
// change, for example a terminating IPAddress. This is not an error. The caller
// must requeue the IPPool after this duration. The duration is set only when
// the error is nil. If there is an error, the error decides the requeue.
func (m *IPPoolManager) UpdateAddresses(ctx context.Context) (int, time.Duration, error) {
	if m.IPPool.Status.LastUpdated == nil {
		m.IPPool.Status.LastUpdated = m.IPPool.CreationTimestamp.DeepCopy()
	}
	addresses, err := m.getIndexes(ctx)
	if err != nil {
		m.Log.Error(err, "Failed to update addresses: can't get pool indexes")
		return 0, 0, err
	}

	var errorsFound []error
	var re ReconcileError
	transient := false
	requeue := time.Duration(math.MaxInt64)

	// An error in one pass does not stop the other pass. The map keeps the IPs
	// that are in use, also the IP of a terminating IPAddress.
	addresses, m3Requeue, m3Err := m.m3UpdateAddresses(ctx, addresses)
	if m3Err != nil {
		if errors.As(m3Err, &re) && re.IsTransient() {
			transient, requeue = true, min(requeue, re.GetRequeueAfter())
		}
		errorsFound = append(errorsFound, m3Err)
	}

	_, capiRequeue, capiErr := m.capiUpdateAddresses(ctx, addresses)
	if capiErr != nil {
		if errors.As(capiErr, &re) && re.IsTransient() {
			transient, requeue = true, min(requeue, re.GetRequeueAfter())
		}
		errorsFound = append(errorsFound, capiErr)
	}

	// Count by claim, not by IP: two claims that hold the same IP are two holders.
	count := len(m.IPPool.Status.Allocations)
	requeueAfter := minRequeue(m3Requeue, capiRequeue)
	if len(errorsFound) > 0 {
		// When there is an error, the error alone decides the requeue, and the
		// returned duration is 0. Plain errors in the same pass are already
		// logged where they happen.
		if transient {
			// A transient error wins: the pool is requeued after the smallest
			// delay. Also use the wait for a terminating IPAddress if it is
			// shorter. Do not use minRequeue here: a transient delay of 0 means
			// "requeue now", and it must win.
			if requeueAfter > 0 {
				requeue = min(requeue, requeueAfter)
			}
			return count, 0, WithTransientError(errors.Join(errorsFound...), requeue)
		}
		// Flatten to a plain string error (not %w) so errors.As cannot find an
		// inner ReconcileError and controller-runtime treats this as a plain
		// error and backs off. The pool is retried with that backoff, so a
		// terminating IPAddress is also checked again then.
		return count, 0, errors.New(errors.Join(errorsFound...).Error())
	}
	if err := m.updateAddressCounts(count); err != nil {
		// Best-effort: don't fail reconcile just because counts can't be computed.
		m.Log.Error(err, "Failed to update IP address counts")
	}
	return count, requeueAfter, nil
}

// updateAddressCounts computes the total and available IP counts for the pool
// and records them in the status. Total is the sum of all pool sizes, and available
// is the total minus the number of the addresses currently in use (inUse).
func (m *IPPoolManager) updateAddressCounts(inUse int) error {
	var total int64
	for _, pool := range m.IPPool.Spec.Pools {
		size, err := ipamv1.GetPoolSize(pool)
		if err != nil {
			// The pool is well-formed but too large to represent as an int
			// (e.g. a very large IPv6 subnet): report an overflowed capacity
			// rather than treating it as a failure.
			if errors.Is(err, ipamv1.ErrPoolSizeOverflow) {
				m.setCapacityCapped()
				return nil
			}
			// The pool could not be sized at all: clear any previously
			// published counts so we don't leave stale values.
			m.clearAddressCounts()
			return fmt.Errorf("failed to get pool size: %w", err)
		}
		// GetPoolSize bounds each pool to int, guard the sum so it can't wrap.
		if total > math.MaxInt64-int64(size) {
			m.setCapacityCapped()
			return nil
		}
		total += int64(size)
	}

	available := total - int64(inUse)
	if available < 0 {
		available = 0
	}

	if m.IPPool.Status.CapacityCapped ||
		m.IPPool.Status.Capacity == nil || *m.IPPool.Status.Capacity != total ||
		m.IPPool.Status.AvailableIPCount == nil || *m.IPPool.Status.AvailableIPCount != available {
		m.IPPool.Status.CapacityCapped = false
		m.IPPool.Status.Capacity = &total
		m.IPPool.Status.AvailableIPCount = &available
		m.updateStatusTimestamp()
	}
	return nil
}

// setCapacityCapped records that the combined pool capacity is too large to
// represent exactly: Capacity is capped at the int64 maximum, AvailableIPCount
// is left unknown (a huge pool is not actually empty), and CapacityCapped is
// raised.
func (m *IPPoolManager) setCapacityCapped() {
	maxCapacity := int64(math.MaxInt64)
	if m.IPPool.Status.CapacityCapped &&
		m.IPPool.Status.Capacity != nil && *m.IPPool.Status.Capacity == maxCapacity &&
		m.IPPool.Status.AvailableIPCount == nil {
		return
	}
	m.IPPool.Status.CapacityCapped = true
	m.IPPool.Status.Capacity = &maxCapacity
	m.IPPool.Status.AvailableIPCount = nil
	m.updateStatusTimestamp()
}

// clearAddressCounts drops any previously published counts when the pool can no
// longer be sized, so the status does not report stale values.
func (m *IPPoolManager) clearAddressCounts() {
	if !m.IPPool.Status.CapacityCapped &&
		m.IPPool.Status.Capacity == nil && m.IPPool.Status.AvailableIPCount == nil {
		return
	}
	m.IPPool.Status.CapacityCapped = false
	m.IPPool.Status.Capacity = nil
	m.IPPool.Status.AvailableIPCount = nil
	m.updateStatusTimestamp()
}

// m3UpdateAddresses manages the ipclaims.ipam.metal3.io and creates or deletes IPAddress.ipam.metal3.io accordingly.
// addresses holds the addresses in use (capi and metal3). It returns the updated
// map and the smallest requeue duration that a claim asked for (0 if none).
func (m *IPPoolManager) m3UpdateAddresses(ctx context.Context,
	addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, time.Duration, error) {
	// get list of IPClaim objects
	addressClaimObjects := ipamv1.IPClaimList{}
	// without this ListOption, all namespaces would be including in the listing
	opts := &client.ListOptions{
		Namespace: m.IPPool.Namespace,
	}

	err := m.client.List(ctx, &addressClaimObjects, opts)
	if err != nil {
		m.Log.Error(err, "Failed to update addresses for IPClaims: can't list IPClaims")
		return addresses, 0, err
	}

	var errorsFound []error
	var re ReconcileError
	requeue := time.Duration(math.MaxInt64)
	transient := false
	var requeueAfter time.Duration
	// Iterate over the IPClaim objects to find all addresses and objects
	for _, addressClaim := range addressClaimObjects.Items {
		// If IPPool does not point to this object, discard
		if addressClaim.Spec.Pool.Name != m.IPPool.Name {
			continue
		}

		if addressClaim.Status.Address != nil && addressClaim.Status.ErrorMessage == nil &&
			addressClaim.DeletionTimestamp.IsZero() {
			continue
		}

		var claimRequeue time.Duration
		addresses, claimRequeue, err = m.updateAddress(ctx, &addressClaim, addresses)
		requeueAfter = minRequeue(requeueAfter, claimRequeue)
		if err != nil {
			errorsFound = append(errorsFound, err)
			if errors.As(err, &re) && re.IsTransient() {
				transient, requeue = true, min(requeue, re.GetRequeueAfter())
				m.Log.V(dbgLvl).Info("Failed to update address for IPClaim, will requeue", "IPClaim", addressClaim.Name, "error", err.Error())
			} else {
				m.Log.Error(err, "Failed to update address for IPClaim, will retry with backoff", "IPClaim", addressClaim.Name)
			}
		}
	}
	if len(errorsFound) > 0 {
		if transient {
			m.Log.Info("Failed to update some IPClaims, requeuing. Enable debug log level for details",
				"failures", len(errorsFound), "requeueAfter", requeue)
			return addresses, requeueAfter, WithTransientError(errors.Join(errorsFound...), requeue)
		}
		// Flattened to a plain error, see UpdateAddresses.
		return addresses, requeueAfter, errors.New(errors.Join(errorsFound...).Error())
	}
	return addresses, requeueAfter, nil
}

// capiUpdateAddresses manages the ipaddressclaims.ipam.cluster.x-k8s.io and creates or deletes IPAddress.ipam.cluster.x-k8s.io accordingly.
// addresses holds the addresses in use (capi and metal3). It returns the updated
// map and the smallest requeue duration that a claim asked for (0 if none).
func (m *IPPoolManager) capiUpdateAddresses(ctx context.Context,
	addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, time.Duration, error) {
	// get list of IPClaim objects
	addressClaimObjects := capipamv1.IPAddressClaimList{}
	// without this ListOption, all namespaces would be including in the listing
	opts := &client.ListOptions{
		Namespace: m.IPPool.Namespace,
	}

	err := m.client.List(ctx, &addressClaimObjects, opts)
	if err != nil {
		m.Log.Error(err, "Failed to update addresses for IPAddressClaims: can't list IPAddressClaims")
		return addresses, 0, err
	}

	var errorsFound []error
	var re ReconcileError
	requeue := time.Duration(math.MaxInt64)
	transient := false
	var requeueAfter time.Duration
	// Iterate over the IPAddressClaim objects to find all addresses and objects
	for _, addressClaim := range addressClaimObjects.Items {
		// If IPPool does not point to this object, discard
		if addressClaim.Spec.PoolRef.Name != m.IPPool.Name {
			continue
		}

		if addressClaim.Status.AddressRef.Name != "" && !anyErrorInExistingClaim(addressClaim) &&
			addressClaim.DeletionTimestamp.IsZero() {
			continue
		}

		var claimRequeue time.Duration
		addresses, claimRequeue, err = m.capiUpdateAddress(ctx, &addressClaim, addresses)
		requeueAfter = minRequeue(requeueAfter, claimRequeue)
		if err != nil {
			errorsFound = append(errorsFound, err)
			if errors.As(err, &re) && re.IsTransient() {
				transient, requeue = true, min(requeue, re.GetRequeueAfter())
				m.Log.V(dbgLvl).Info("Failed to update address for IPAddressClaim, will requeue", "IPAddressClaim", addressClaim.Name, "error", err.Error())
			} else {
				m.Log.Error(err, "Failed to update address for IPAddressClaim, will retry with backoff", "IPAddressClaim", addressClaim.Name)
			}
		}
	}
	if len(errorsFound) > 0 {
		if transient {
			m.Log.Info("Failed to update some IPAddressClaims, requeuing. Enable debug log level for details",
				"failures", len(errorsFound), "requeueAfter", requeue)
			return addresses, requeueAfter, WithTransientError(errors.Join(errorsFound...), requeue)
		}
		// Flattened to a plain error, see UpdateAddresses.
		return addresses, requeueAfter, errors.New(errors.Join(errorsFound...).Error())
	}
	return addresses, requeueAfter, nil
}

// UpdateAddress creates metal3 ipaddress or deletes it. Address can be deleted if it
// doesn't have finalizers or only has the ipamv1.IPClaimFinalizer
// Return a map where IP addresses is key and value is the associated (metal3 and/or capi) claim's name.
// The returned duration is not zero when the claim must be processed again later.
func (m *IPPoolManager) updateAddress(ctx context.Context,
	addressClaim *ipamv1.IPClaim, addresses map[ipamv1.IPAddressStr]string,
) (_ map[ipamv1.IPAddressStr]string, _ time.Duration, rerr error) {
	var err error
	var helper *patch.Helper
	helper, err = patch.NewHelper(addressClaim, m.client)
	if err != nil {
		return addresses, 0, fmt.Errorf("failed to init patch helper: %w", err)
	}
	deleted := false
	// Always patch addressClaim exiting this function so we can persist any changes.
	defer func() {
		if deleted {
			return
		}
		err = helper.Patch(ctx, addressClaim)
		if err != nil {
			m.Log.Error(err, "failed to Patch IPClaim")
			rerr = err
		}
	}()

	addressClaim.Status.ErrorMessage = nil

	if addressClaim.DeletionTimestamp.IsZero() {
		addresses, err = m.createAddress(ctx, addressClaim, addresses)
		if err != nil {
			return addresses, 0, err
		}
	} else {
		// Check if this claim is in use. Does it have any other finalizers than our own?
		// If it is no longer in use, proceed to delete the associated IPAddress
		if len(addressClaim.Finalizers) > 1 ||
			(len(addressClaim.Finalizers) == 1 && !Contains(addressClaim.Finalizers, ipamv1.IPClaimFinalizer)) {
			m.Log.Info("IPClaim is still in use (has other finalizers). Cannot delete IPAddress.",
				"IPClaim", addressClaim.Name, "Finalizers", addressClaim.Finalizers)
			return addresses, 0, nil
		}

		var requeueAfter time.Duration
		addresses, requeueAfter, err = m.deleteAddress(ctx, addressClaim, addresses)
		if err != nil {
			return addresses, 0, err
		}
		if requeueAfter > 0 {
			// The IPAddress still exists. The claim keeps its finalizer, so
			// patch the claim as usual.
			return addresses, requeueAfter, nil
		}
		deleted = true
	}
	return addresses, 0, nil
}

// capiUpdateAddress creates capi ipaddress or deletes it. Address can be deleted if it
// doesn't have finalizers or only has the ipamv1.IPClaimFinalizer
// Return a map where IP addresses is key and value is the associated (metal3 and/or capi) claim's name.
// The returned duration is not zero when the claim must be processed again later.
func (m *IPPoolManager) capiUpdateAddress(ctx context.Context,
	addressClaim *capipamv1.IPAddressClaim, addresses map[ipamv1.IPAddressStr]string,
) (_ map[ipamv1.IPAddressStr]string, _ time.Duration, rerr error) {
	var err error
	var helper *patch.Helper
	helper, err = patch.NewHelper(addressClaim, m.client)
	if err != nil {
		return addresses, 0, fmt.Errorf("failed to init patch helper: %w", err)
	}
	deleted := false
	// Always patch addressClaim exiting this function so we can persist any changes.
	defer func() {
		if deleted {
			return
		}
		patchErr := helper.Patch(ctx, addressClaim)
		if patchErr != nil {
			m.Log.Error(patchErr, "failed to Patch IPAddressClaim")
			rerr = patchErr
		}
	}()

	if addressClaim.DeletionTimestamp.IsZero() {
		addresses, err = m.capiCreateAddress(ctx, addressClaim, addresses)
		if err != nil {
			return addresses, 0, err
		}
	} else {
		// Check if this claim is in use. Does it have any other finalizers than our own?
		// If it is no longer in use, proceed to delete the associated IPAddress
		if len(addressClaim.Finalizers) > 1 ||
			(len(addressClaim.Finalizers) == 1 && !Contains(addressClaim.Finalizers, IPAddressClaimFinalizer)) {
			m.Log.Info("IPAddressClaim is still in use (has other finalizers). Cannot delete IPAddress.",
				"IPAddressClaim", addressClaim.Name, "Finalizers", addressClaim.Finalizers)
			return addresses, 0, nil
		}

		var requeueAfter time.Duration
		addresses, requeueAfter, err = m.capiDeleteAddress(ctx, addressClaim, addresses)
		if err != nil {
			return addresses, 0, err
		}
		if requeueAfter > 0 {
			// The IPAddress still exists. The claim keeps its finalizer, so
			// patch the claim as usual.
			return addresses, requeueAfter, nil
		}
		deleted = true
	}
	return addresses, 0, nil
}

// allocateAddress gets an (metal3)IpAddress for a (metal3)IPClaim.
// it takes into consideration the possible preallocations.
// Returns an IP address, a prefix, a gateway and a list of DNS servers.
func (m *IPPoolManager) allocateAddress(addressClaim *ipamv1.IPClaim,
	addresses map[ipamv1.IPAddressStr]string,
) (ipamv1.IPAddressStr, int, *ipamv1.IPAddressStr, []ipamv1.IPAddressStr, error) {
	var allocatedAddress ipamv1.IPAddressStr

	// Get pre-allocated addresses
	preAllocatedAddress, ipPreAllocated := m.IPPool.Spec.PreAllocations[addressClaim.Name]
	// If the IP is pre-allocated, the default prefix and gateway are used
	prefix := m.IPPool.Spec.Prefix
	gateway := m.IPPool.Spec.Gateway
	dnsServers := m.IPPool.Spec.DNSServers

	ipAllocated := false

	requestedIP := ipamv1.IPAddressStr(addressClaim.ObjectMeta.Annotations[IPAddressAnnotation])
	isRequestedIPAllocated := false

	if requestedIP != "" {
		if net.ParseIP(string(requestedIP)) == nil {
			msg := fmt.Sprintf("Invalid ipAddress annotation %q: not a valid IP address", requestedIP)
			addressClaim.Status.ErrorMessage = ptr.To(msg)
			return "", 0, nil, []ipamv1.IPAddressStr{}, errors.New(msg)
		}
	}

	// Conflict-case, claim is preAllocated but has requested different IP
	if requestedIP != "" && ipPreAllocated && !m.ipEqual(requestedIP, preAllocatedAddress) {
		addressClaim.Status.ErrorMessage = ptr.To("PreAllocation and requested ip address are conflicting")
		return "", 0, nil, []ipamv1.IPAddressStr{}, errors.New("PreAllocation and requested ip address are conflicting")
	}

	for _, pool := range m.IPPool.Spec.Pools {
		if ipAllocated {
			break
		}

		// PreAllocations and requestedIP look up the IP in the pool directly.
		// When both are set they are equal, see the conflict check above.
		if ipPreAllocated || requestedIP != "" {
			wantedIP := requestedIP
			if wantedIP == "" {
				wantedIP = preAllocatedAddress
			}
			var inPool bool
			allocatedAddress, inPool = m.findIPInPool(pool, wantedIP)
			if inPool {
				if requestedIP != "" {
					isRequestedIPAllocated = true
				}
				if _, ok := addresses[allocatedAddress]; ipPreAllocated || !ok {
					ipAllocated = true
				}
			}
		} else {
			allocatedAddress, ipAllocated = m.selectIPFromPool(pool, addresses)
		}

		if ipAllocated {
			if pool.Prefix != 0 {
				prefix = pool.Prefix
			}
			if pool.Gateway != nil {
				gateway = pool.Gateway
			}
			if len(pool.DNSServers) != 0 {
				dnsServers = pool.DNSServers
			}
		}
	}
	// We did not get requestedIp as it did not match with any available IP
	if requestedIP != "" && isRequestedIPAllocated && !ipAllocated {
		addressClaim.Status.ErrorMessage = ptr.To("Requested IP not available")
		return "", 0, nil, []ipamv1.IPAddressStr{}, WithTransientError(errors.New("requested IP not available"), requeueAfterNoFreeIP)
	}
	// We have a preallocated IP but we did not find it in the pools! It means it is
	// misconfigured
	if !ipAllocated && ipPreAllocated {
		addressClaim.Status.ErrorMessage = ptr.To("Pre-allocated IP out of bounds")
		return "", 0, nil, []ipamv1.IPAddressStr{}, errors.New("pre-allocated IP out of bounds")
	}
	if !ipAllocated {
		addressClaim.Status.ErrorMessage = ptr.To("Exhausted IP Pools")
		return "", 0, nil, []ipamv1.IPAddressStr{}, WithTransientError(errors.New("exhausted IP pools"), requeueAfterPoolExhausted)
	}
	return allocatedAddress, prefix, gateway, dnsServers, nil
}

// capiAllocateAddress gets an (capi)IpAddress for a (capi)IPAddressClaim.
// it takes into consideration the possible preallocations.
// Returns an IP address, a prefix and a gateway.
func (m *IPPoolManager) capiAllocateAddress(addressClaim *capipamv1.IPAddressClaim,
	addresses map[ipamv1.IPAddressStr]string,
) (ipamv1.IPAddressStr, int32, *ipamv1.IPAddressStr, error) {
	var allocatedAddress ipamv1.IPAddressStr

	// Get pre-allocated addresses
	preAllocatedAddress, ipPreAllocated := m.IPPool.Spec.PreAllocations[addressClaim.Name]
	// If the IP is pre-allocated, the default prefix and gateway are used
	prefix := m.IPPool.Spec.Prefix
	gateway := m.IPPool.Spec.Gateway

	ipAllocated := false

	requestedIP := ipamv1.IPAddressStr(addressClaim.ObjectMeta.Annotations[IPAddressAnnotation])
	isRequestedIPAllocated := false

	if requestedIP != "" {
		if net.ParseIP(string(requestedIP)) == nil {
			msg := fmt.Sprintf("Invalid ipAddress annotation %q: not a valid IP address", requestedIP)
			meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
				Type:    capipamv1.IPAddressClaimReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
				Message: msg,
			})
			return "", 0, nil, errors.New(msg)
		}
	}

	// Conflict-case, claim is preAllocated but has requested different IP
	if requestedIP != "" && ipPreAllocated && !m.ipEqual(requestedIP, preAllocatedAddress) {
		meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
			Type:    capipamv1.IPAddressClaimReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
			Message: "PreAllocation and requested ip address are conflicting",
		})
		return "", 0, nil, errors.New("PreAllocation and requested ip address are conflicting")
	}

	for _, pool := range m.IPPool.Spec.Pools {
		if ipAllocated {
			break
		}

		// PreAllocations and requestedIP look up the IP in the pool directly.
		// When both are set they are equal, see the conflict check above.
		if ipPreAllocated || requestedIP != "" {
			wantedIP := requestedIP
			if wantedIP == "" {
				wantedIP = preAllocatedAddress
			}
			var inPool bool
			allocatedAddress, inPool = m.findIPInPool(pool, wantedIP)
			if inPool {
				if requestedIP != "" {
					isRequestedIPAllocated = true
				}
				if _, ok := addresses[allocatedAddress]; ipPreAllocated || !ok {
					ipAllocated = true
				}
			}
		} else {
			allocatedAddress, ipAllocated = m.selectIPFromPool(pool, addresses)
		}

		if ipAllocated {
			if pool.Prefix != 0 {
				prefix = pool.Prefix
			}
			if pool.Gateway != nil {
				gateway = pool.Gateway
			}
		}
	}
	// We did not get requestedIp as it did not match with any available IP
	if requestedIP != "" && isRequestedIPAllocated && !ipAllocated {
		meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
			Type:    capipamv1.IPAddressClaimReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
			Message: "Requested IP not available",
		})
		return "", 0, nil, WithTransientError(errors.New("requested IP not available"), requeueAfterNoFreeIP)
	}
	// We have a preallocated IP but we did not find it in the pools! It means it is
	// misconfigured
	if !ipAllocated && ipPreAllocated {
		meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
			Type:    capipamv1.IPAddressClaimReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
			Message: "Pre-allocated IP out of bounds",
		})
		return "", 0, nil, errors.New("pre-allocated IP out of bounds")
	}
	if !ipAllocated {
		meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
			Type:    capipamv1.IPAddressClaimReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  capipamv1.IPAddressClaimReadyPoolExhaustedReason,
			Message: "Exhausted IP Pools",
		})
		return "", 0, nil, WithTransientError(errors.New("exhausted IP pools"), requeueAfterPoolExhausted)
	}
	if prefix < 0 || prefix > 128 {
		meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
			Type:    capipamv1.IPAddressClaimReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
			Message: "Invalid prefix value, it must be between 0 and 128",
		})
		return "", 0, nil, errors.New("invalid prefix value, it must be between 0 and 128")
	}
	prefixInt32 := int32(prefix)
	return allocatedAddress, prefixInt32, gateway, nil
}

// createAddress creates a (metal3)IPAddress object
// Returns an updated map where IP addresses is key
// and value is the associated (metal3 and/or capi) claim's name.
func (m *IPPoolManager) createAddress(ctx context.Context,
	addressClaim *ipamv1.IPClaim, addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, error) {
	if !Contains(addressClaim.Finalizers, ipamv1.IPClaimFinalizer) {
		addressClaim.Finalizers = append(addressClaim.Finalizers,
			ipamv1.IPClaimFinalizer,
		)
	}

	if allocatedAddress, ok := m.IPPool.Status.Allocations[addressClaim.Name]; ok {
		// Check if allocation map already has an entry for this claim. Before
		// re-linking the claim to it, verify the referenced IPAddress object
		// still exists.
		addressName := m.formatAddressName(allocatedAddress)
		existingAddress := &ipamv1.IPAddress{}
		err := m.client.Get(ctx, client.ObjectKey{
			Name:      addressName,
			Namespace: m.IPPool.Namespace,
		}, existingAddress)
		switch {
		case err != nil:
			// Read error (e.g. NotFound): returned below.
		case !existingAddress.DeletionTimestamp.IsZero():
			// The IPAddress object exists but is being deleted. We must not re-link the claim to it.
			// Mark the error as transient so the reconcile loop will retry after the specified duration.
			err = WithTransientError(
				fmt.Errorf("allocated IPAddress %s is being deleted, waiting for deletion to complete", addressName),
				requeueAfterIPAddressDeletion,
			)
		case !hasOwnerRefWithUID(existingAddress.OwnerReferences, addressClaim.UID):
			// Make sure this claim is requeued alternatively we could put
			// an error status on it
			addressClaim.Status.Address = nil
			// The IPAddress belongs to a previous IPClaim with the same name.
			// Names are unique, so that claim is gone and this IPAddress is
			// orphaned. Delete it so the next reconcile allocates a fresh address.
			m.Log.Info("Deleting orphaned IPAddress owned by a previous IPClaim",
				"IPAddress", addressName, "IPClaim", addressClaim.Name)
			existingAddress.Finalizers = Filter(existingAddress.Finalizers,
				ipamv1.IPAddressFinalizer,
			)
			if err = updateObject(ctx, m.client, existingAddress); err != nil &&
				!apierrors.IsNotFound(err) {
				return addresses, err
			}
			if err = deleteObject(ctx, m.client, existingAddress); err != nil {
				return addresses, err
			}
			err = WithTransientError(
				fmt.Errorf("deleted orphaned IPAddress %s owned by a previous IPClaim, requeuing", addressName),
				requeueAfterIPAddressDeletion,
			)
		default:
			// A non-terminating IPAddress object owned by this claim exists, so
			// we can safely re-link the claim to it.
			addressClaim.Status.Address = &corev1.ObjectReference{
				Name:      addressName,
				Namespace: m.IPPool.Namespace,
			}
			return addresses, nil
		}
		// The IPAddress object does not exist: the allocation in the pool is stale.
		// This should be transient and resolved on the next reconcile loop. We
		// return the error and let the next reconcile attempt handle it.
		return addresses, err
	}

	// Get a new index for this machine
	m.Log.Info("Getting address", "Claim", addressClaim.Name)
	// Get a new IP for this owner. Reserve it before creating the IPAddress
	// object: if a claim of the other kind wins the race for the same IP, our
	// reservation attempt is rejected and we try a different candidate.
	var allocatedAddress ipamv1.IPAddressStr
	var prefix int
	var gateway *ipamv1.IPAddressStr
	var dnsServers []ipamv1.IPAddressStr
	for {
		var err error
		allocatedAddress, prefix, gateway, dnsServers, err = m.allocateAddress(addressClaim, addresses)
		if err != nil {
			return addresses, err
		}
		reserved, err := m.reserveIP(ctx, allocatedAddress, addressClaim.Name)
		if err != nil {
			return addresses, err
		}
		if reserved {
			break
		}
		if m.hasFixedIPRequest(addressClaim.Name, addressClaim.ObjectMeta.Annotations) {
			addressClaim.Status.ErrorMessage = ptr.To("Requested IP already reserved by another claim")
			return addresses, WithTransientError(errors.New("requested IP already reserved by another claim"), requeueAfterNoFreeIP)
		}
		// Another claim (possibly of the other kind) reserved this IP first;
		// exclude it locally and pick a different candidate.
		addresses[allocatedAddress] = ""
	}

	// Set the index and IPAddress names
	addressName := m.formatAddressName(allocatedAddress)

	m.Log.Info("Address allocated", "Claim", addressClaim.Name, "address", allocatedAddress)

	// Construct ownerRefs for the IPClaim and the IPPool.
	ownerRefs := []metav1.OwnerReference{
		{
			APIVersion: m.IPPool.APIVersion,
			Kind:       m.IPPool.Kind,
			Name:       m.IPPool.Name,
			UID:        m.IPPool.UID,
		},
		{
			APIVersion: addressClaim.APIVersion,
			Kind:       addressClaim.Kind,
			Name:       addressClaim.Name,
			UID:        addressClaim.UID,
		},
	}

	// Create the IPAddress object, with an Owner ref to the IPClaim and
	// the IPPool. Also add a finalizer.
	addressObject := &ipamv1.IPAddress{
		TypeMeta: metav1.TypeMeta{
			Kind:       "IPAddress",
			APIVersion: ipamv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            addressName,
			Namespace:       m.IPPool.Namespace,
			Finalizers:      []string{ipamv1.IPAddressFinalizer},
			OwnerReferences: ownerRefs,
			Labels:          addressClaim.Labels,
		},
		Spec: ipamv1.IPAddressSpec{
			Address: allocatedAddress,
			Pool: corev1.ObjectReference{
				Name:      m.IPPool.Name,
				Namespace: m.IPPool.Namespace,
			},
			Claim: corev1.ObjectReference{
				Name:      addressClaim.Name,
				Namespace: m.IPPool.Namespace,
			},
			Prefix:     prefix,
			Gateway:    gateway,
			DNSServers: dnsServers,
		},
	}

	// Create the IPAddress object. If we get a conflict (that will set
	// Transient error), then requeue to retrigger the reconciliation with
	// the new state
	if err := createObject(ctx, m.client, addressObject); err != nil {
		var reconcileError ReconcileError
		if !errors.As(err, &reconcileError) {
			addressClaim.Status.ErrorMessage = ptr.To("Failed to create associated IPAddress object")
			return addresses, err
		}
		// createObject returns a ReconcileError only for AlreadyExists. An
		// IPAddress for this IP exists, but the cached list did not show it.
		// Reserve the IP, so that the next claims in this reconcile (also the
		// CAPI pass) do not get it. The owner is not known, so use an empty name.
		addresses[allocatedAddress] = ""
		return addresses, err
	}

	m.IPPool.Status.Allocations[addressClaim.Name] = allocatedAddress
	addresses[allocatedAddress] = addressClaim.Name

	addressClaim.Status.Address = &corev1.ObjectReference{
		Name:      addressName,
		Namespace: m.IPPool.Namespace,
	}

	return addresses, nil
}

// capiCreateAddress creates a (capi)IPAddress object
// Returns an updated map where IP addresses is key
// and value is the associated (metal3 and/or capi) claim's name.
func (m *IPPoolManager) capiCreateAddress(ctx context.Context,
	addressClaim *capipamv1.IPAddressClaim, addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, error) {
	if !Contains(addressClaim.Finalizers, IPAddressClaimFinalizer) {
		addressClaim.Finalizers = append(addressClaim.Finalizers,
			IPAddressClaimFinalizer,
		)
	}

	if allocatedAddress, ok := m.IPPool.Status.Allocations[addressClaim.Name]; ok {
		// Check if allocation map already has an entry for this claim. Before
		// re-linking the claim to it, verify the referenced IPAddress object
		// still exists.
		addressName := m.formatAddressName(allocatedAddress)
		existingAddress := &capipamv1.IPAddress{}
		err := m.client.Get(ctx, client.ObjectKey{
			Name:      addressName,
			Namespace: m.IPPool.Namespace,
		}, existingAddress)
		switch {
		case err != nil:
			// Read error (e.g. NotFound): returned below.
		case !existingAddress.DeletionTimestamp.IsZero():
			// The IPAddress object exists but is being deleted. We must not re-link the claim to it.
			// Mark the error as transient so the reconcile loop will retry after the specified duration.
			err = WithTransientError(
				fmt.Errorf("allocated IPAddress %s is being deleted, waiting for deletion to complete", addressName),
				requeueAfterIPAddressDeletion,
			)
		case !hasOwnerRefWithUID(existingAddress.OwnerReferences, addressClaim.UID):
			addressClaim.Status.AddressRef = capipamv1.IPAddressReference{}
			// The IPAddress belongs to a previous IPAddressClaim with the same
			// name. Names are unique, so that claim is gone and this IPAddress
			// is orphaned. Delete it so the next reconcile allocates a fresh
			// address.
			m.Log.Info("Deleting orphaned IPAddress owned by a previous IPAddressClaim",
				"IPAddress", addressName, "IPAddressClaim", addressClaim.Name)
			existingAddress.Finalizers = Filter(existingAddress.Finalizers,
				IPAddressFinalizer,
			)
			if err = updateObject(ctx, m.client, existingAddress); err != nil &&
				!apierrors.IsNotFound(err) {
				return addresses, err
			}
			if err = deleteObject(ctx, m.client, existingAddress); err != nil {
				return addresses, err
			}
			err = WithTransientError(
				fmt.Errorf("deleted orphaned IPAddress %s owned by a previous IPAddressClaim, requeuing", addressName),
				requeueAfterIPAddressDeletion,
			)
		default:
			// A non-terminating IPAddress object owned by this claim exists, so
			// we can safely re-link the claim to it.
			addressClaim.Status.AddressRef = capipamv1.IPAddressReference{
				Name: addressName,
			}
			meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
				Type:   capipamv1.IPAddressClaimReadyCondition,
				Status: metav1.ConditionTrue,
			})
			return addresses, nil
		}
		// The IPAddress object does not exist: the allocation in the pool is stale.
		// This should be transient and resolved on the next reconcile loop. We
		// return the error and let the next reconcile attempt handle it.
		return addresses, err
	}

	// Get a new index for this machine
	m.Log.Info("Getting address", "Claim", addressClaim.Name)
	// Get a new IP for this owner. Reserve it before creating the IPAddress
	// object: if a claim of the other kind wins the race for the same IP, our
	// reservation attempt is rejected and we try a different candidate.
	var allocatedAddress ipamv1.IPAddressStr
	var prefix int32
	var gateway *ipamv1.IPAddressStr
	for {
		var err error
		allocatedAddress, prefix, gateway, err = m.capiAllocateAddress(addressClaim, addresses)
		if err != nil {
			return addresses, err
		}
		reserved, err := m.reserveIP(ctx, allocatedAddress, addressClaim.Name)
		if err != nil {
			return addresses, err
		}
		if reserved {
			break
		}
		if m.hasFixedIPRequest(addressClaim.Name, addressClaim.ObjectMeta.Annotations) {
			meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
				Type:    capipamv1.IPAddressClaimReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
				Message: "Requested IP already reserved by another claim",
			})
			return addresses, WithTransientError(errors.New("requested IP already reserved by another claim"), requeueAfterNoFreeIP)
		}
		// Another claim (possibly of the other kind) reserved this IP first;
		// exclude it locally and pick a different candidate.
		addresses[allocatedAddress] = ""
	}

	var gatewayStr string
	if gateway != nil {
		gatewayStr = string(*gateway)
	} else {
		gatewayStr = ""
	}

	// Set the index and IPAddress names
	addressName := m.formatAddressName(allocatedAddress)

	m.Log.Info("Address allocated", "Claim", addressClaim.Name, "address", allocatedAddress)

	// Construct ownerRefs for the IPAddressClaim and the IPPool.
	ownerRefs := []metav1.OwnerReference{
		{
			APIVersion: m.IPPool.APIVersion,
			Kind:       m.IPPool.Kind,
			Name:       m.IPPool.Name,
			UID:        m.IPPool.UID,
		},
		{
			APIVersion: addressClaim.APIVersion,
			Kind:       addressClaim.Kind,
			Name:       addressClaim.Name,
			UID:        addressClaim.UID,
		},
	}

	// Create the IPAddress object, with an Owner ref to the IPAddressClaim and
	// the IPPool. Also add a finalizer.
	addressObject := &capipamv1.IPAddress{
		TypeMeta: metav1.TypeMeta{
			Kind:       "IPAddress",
			APIVersion: capipamv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            addressName,
			Namespace:       m.IPPool.Namespace,
			Finalizers:      []string{IPAddressFinalizer},
			OwnerReferences: ownerRefs,
			Labels:          addressClaim.Labels,
		},
		Spec: capipamv1.IPAddressSpec{
			Address: string(allocatedAddress),
			PoolRef: capipamv1.IPPoolReference{
				Name:     m.IPPool.Name,
				Kind:     m.IPPool.Kind,
				APIGroup: APIGroup,
			},
			ClaimRef: capipamv1.IPAddressClaimReference{
				Name: addressClaim.Name,
			},
			Prefix:  &prefix,
			Gateway: gatewayStr,
		},
	}

	// Create the IPAddress object. If we get a conflict (that will set
	// Transient error), then requeue to retrigger the reconciliation with
	// the new state
	if err := createObject(ctx, m.client, addressObject); err != nil {
		var reconcileError ReconcileError
		if !errors.As(err, &reconcileError) {
			meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
				Type:    capipamv1.IPAddressClaimReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  capipamv1.IPAddressClaimReadyAllocationFailedReason,
				Message: "Failed to create associated IPAddress object",
			})
			return addresses, err
		}
		// AlreadyExists: reserve the IP for the rest of this reconcile, see createAddress.
		addresses[allocatedAddress] = ""
		return addresses, err
	}

	m.IPPool.Status.Allocations[addressClaim.Name] = allocatedAddress
	addresses[allocatedAddress] = addressClaim.Name

	addressClaim.Status.AddressRef = capipamv1.IPAddressReference{
		Name: addressName,
	}

	meta.SetStatusCondition(&addressClaim.Status.Conditions, metav1.Condition{
		Type:   capipamv1.IPAddressClaimReadyCondition,
		Status: metav1.ConditionTrue,
	})

	return addresses, nil
}

// deleteAddress removes the finalizer from the IPClaim and deletes the associated IPAddress.
func (m *IPPoolManager) deleteAddress(ctx context.Context,
	addressClaim *ipamv1.IPClaim, addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, time.Duration, error) {
	m.Log.Info("Deleting IPAddress associated with IPClaim", "IPClaim", addressClaim.Name)

	allocatedAddress, ok := m.IPPool.Status.Allocations[addressClaim.Name]
	if ok {
		// Try to get the IPAddress. if it succeeds, delete it
		ipAddress := &ipamv1.IPAddress{}
		key := client.ObjectKey{
			Name:      m.formatAddressName(allocatedAddress),
			Namespace: m.IPPool.Namespace,
		}
		err := m.client.Get(ctx, key, ipAddress)
		if err != nil && !apierrors.IsNotFound(err) {
			addressClaim.Status.ErrorMessage = ptr.To("Failed to get associated IPAddress object")
			return addresses, 0, err
		} else if err == nil {
			// Remove the finalizer
			ipAddress.Finalizers = Filter(ipAddress.Finalizers,
				ipamv1.IPAddressFinalizer,
			)
			err = updateObject(ctx, m.client, ipAddress)
			if err != nil && !apierrors.IsNotFound(err) {
				m.Log.Info("Unable to remove finalizer from IPAddress", "IPAddress", ipAddress.Name)
				return addresses, 0, err
			}
			// Delete the IPAddress
			err = deleteObject(ctx, m.client, ipAddress)
			if err != nil {
				addressClaim.Status.ErrorMessage = ptr.To("Failed to delete associated IPAddress object")
				return addresses, 0, err
			}
			// Other finalizers keep the IPAddress terminating. Keep its IP
			// reserved, the pool allocation and the claim finalizer until
			// the IPAddress is gone, so that no other claim gets the IP.
			if len(ipAddress.Finalizers) > 0 {
				addresses[allocatedAddress] = addressClaim.Name
				m.Log.Info("IPAddress has other finalizers, keeping its IP reserved", "IPAddress", ipAddress.Name, "Finalizers", ipAddress.Finalizers)
				return addresses, requeueAfterIPAddressDeletion, nil
			}
			m.Log.Info("Deleted IPAddress", "IPAddress", ipAddress.Name)
		}
	}
	// Clear the claim's address reference now that the IPAddress is gone.
	addressClaim.Status.Address = nil
	m.updateStatusTimestamp()

	// Free the IP back to the pool's in-use set so it can be re-allocated,
	// unless this claim name is a preallocation. getIndexes re-seeds every
	// PreAllocations IP into the in-use set on each reconcile to keep it
	// reserved for its designated name (even when no IPAddress object exists),
	// so deleting a preallocated entry here would contradict that reservation
	// and let the IP be handed to a different claim.
	if _, ok := m.IPPool.Spec.PreAllocations[addressClaim.Name]; !ok {
		delete(addresses, allocatedAddress)
	}
	delete(m.IPPool.Status.Allocations, addressClaim.Name)
	m.Log.Info("IPClaim removed from IPPool allocations", "IPAddressClaim", addressClaim.Name, "AllocatedAddress", allocatedAddress, "IPPool", m.IPPool.Name)

	// Persist the IPPool allocation removal NOW, before removing the IPClaim
	// finalizer. Patch the IPPool object so that in-memory changes to its
	// Status.Allocations are made durable immediately, rather than
	// only by the IPPool controller's deferred Patch at the end of Reconcile.
	obj := &ipamv1.IPPool{}
	key := client.ObjectKey{Name: m.IPPool.Name, Namespace: m.IPPool.Namespace}
	if err := m.client.Get(ctx, key, obj); err != nil {
		return addresses, 0, err
	}
	helper, err := patch.NewHelper(obj, m.client)
	if err != nil {
		return addresses, 0, fmt.Errorf("failed to init patch helper for IPPool: %w", err)
	}
	delete(obj.Status.Allocations, addressClaim.Name)
	// Do not remove a reservation that another claim holds (old cross-kind duplicate).
	if obj.Status.Reservations[allocatedAddress] == addressClaim.Name {
		delete(obj.Status.Reservations, allocatedAddress)
	}
	obj.Status.LastUpdated = m.IPPool.Status.LastUpdated
	if err = helper.Patch(ctx, obj); err != nil {
		return addresses, 0, err
	}

	// The IPPool allocation for this claim is now removed, so it is safe
	// to remove the finalizer.
	addressClaim.Finalizers = Filter(addressClaim.Finalizers,
		ipamv1.IPClaimFinalizer,
	)
	err = updateObject(ctx, m.client, addressClaim)
	if err != nil && !apierrors.IsNotFound(err) {
		m.Log.Info("Unable to remove finalizer from IPClaim", "IPClaim", addressClaim.Name)
		return addresses, 0, err
	}
	return addresses, 0, nil
}

// capideleteAddress removes the finalizer from the IPClaim and deletes the associated IPAddress.
func (m *IPPoolManager) capiDeleteAddress(ctx context.Context,
	addressClaim *capipamv1.IPAddressClaim, addresses map[ipamv1.IPAddressStr]string,
) (map[ipamv1.IPAddressStr]string, time.Duration, error) {
	m.Log.Info("Deleting IPAddress associated with IPAddressClaim", "IPAddressClaim", addressClaim.Name)

	allocatedAddress, ok := m.IPPool.Status.Allocations[addressClaim.Name]
	if ok {
		// Try to get the IPAddress. if it succeeds, delete it
		ipAddress := &capipamv1.IPAddress{}
		key := client.ObjectKey{
			Name:      m.formatAddressName(allocatedAddress),
			Namespace: m.IPPool.Namespace,
		}
		err := m.client.Get(ctx, key, ipAddress)
		if err != nil && !apierrors.IsNotFound(err) {
			m.Log.Error(err, "Failed to get associated IPAddress object", "IPAddress", ipAddress.Name)
			return addresses, 0, err
		} else if err == nil {
			// Remove the finalizer
			ipAddress.Finalizers = Filter(ipAddress.Finalizers,
				IPAddressFinalizer,
			)
			err = updateObject(ctx, m.client, ipAddress)
			if err != nil && !apierrors.IsNotFound(err) {
				m.Log.Error(err, "Unable to remove finalizer from IPAddress", "IPAddress", ipAddress.Name)
				return addresses, 0, err
			}
			// Delete the IPAddress
			err = deleteObject(ctx, m.client, ipAddress)
			if err != nil {
				m.Log.Error(err, "Failed to delete associated IPAddress object", "IPAddress", ipAddress.Name)
				return addresses, 0, err
			}
			// Other finalizers keep the IPAddress terminating. Keep its IP
			// reserved, the pool allocation and the claim finalizer until
			// the IPAddress is gone, so that no other claim gets the IP.
			if len(ipAddress.Finalizers) > 0 {
				addresses[allocatedAddress] = addressClaim.Name
				m.Log.Info("IPAddress has other finalizers, keeping its IP reserved", "IPAddress", ipAddress.Name, "Finalizers", ipAddress.Finalizers)
				return addresses, requeueAfterIPAddressDeletion, nil
			}
			m.Log.Info("Deleted IPAddress", "IPAddress", ipAddress.Name)
		}
	}
	// Clear the claim's address reference now that the IPAddress is gone.
	addressClaim.Status.AddressRef.Name = ""
	m.updateStatusTimestamp()

	// Free the IP back to the pool's in-use set so it can be re-allocated,
	// unless this claim name is a preallocation. getIndexes re-seeds every
	// PreAllocations IP into the in-use set on each reconcile to keep it
	// reserved for its designated name (even when no IPAddress object exists),
	// so deleting a preallocated entry here would contradict that reservation
	// and let the IP be handed to a different claim.
	if _, ok := m.IPPool.Spec.PreAllocations[addressClaim.Name]; !ok {
		delete(addresses, allocatedAddress)
	}
	delete(m.IPPool.Status.Allocations, addressClaim.Name)
	m.Log.Info("IPClaim removed from IPPool allocations", "IPAddressClaim", addressClaim.Name, "AllocatedAddress", allocatedAddress, "IPPool", m.IPPool.Name)

	// Persist the IPPool allocation removal NOW, before removing the IPClaim
	// finalizer. Patch the IPPool object so that in-memory changes to its
	// Status.Allocations are made durable immediately, rather than
	// only by the IPPool controller's deferred Patch at the end of Reconcile.
	obj := &ipamv1.IPPool{}
	key := client.ObjectKey{Name: m.IPPool.Name, Namespace: m.IPPool.Namespace}
	if err := m.client.Get(ctx, key, obj); err != nil {
		return addresses, 0, err
	}
	helper, err := patch.NewHelper(obj, m.client)
	if err != nil {
		return addresses, 0, fmt.Errorf("failed to init patch helper for IPPool: %w", err)
	}
	delete(obj.Status.Allocations, addressClaim.Name)
	// Do not remove a reservation that another claim holds (old cross-kind duplicate).
	if obj.Status.Reservations[allocatedAddress] == addressClaim.Name {
		delete(obj.Status.Reservations, allocatedAddress)
	}
	obj.Status.LastUpdated = m.IPPool.Status.LastUpdated
	if err = helper.Patch(ctx, obj); err != nil {
		return addresses, 0, err
	}

	// The IPPool allocation for this claim is now removed, so it is safe
	// to remove the finalizer.
	addressClaim.Finalizers = Filter(addressClaim.Finalizers,
		IPAddressClaimFinalizer,
	)
	err = updateObject(ctx, m.client, addressClaim)
	if err != nil && !apierrors.IsNotFound(err) {
		m.Log.Info("Unable to remove finalizer from IPAddressClaim", "IPAddressClaim", addressClaim.Name)
		return addresses, 0, err
	}
	return addresses, 0, nil
}

// selectIPFromPool picks an available IP from the given pool based on the allocation strategy.
// Returns the selected IP and true, or empty string and false if no IP is available.
func (m *IPPoolManager) selectIPFromPool(pool ipamv1.Pool, addresses map[ipamv1.IPAddressStr]string) (ipamv1.IPAddressStr, bool) {
	if m.IPPool.Spec.AllocationStrategy == ipamv1.AllocationStrategyRandom {
		// Pick a random offset in the pool and scan forward, wrapping around
		// at the end. This walks each index at most once and returns the first
		// free IP encountered, giving O(1) memory and removing the asymmetry
		// of a fixed-size candidate window.
		size, err := ipamv1.GetPoolSize(pool)
		if err != nil || size <= 0 {
			return "", false
		}
		start := rand.IntN(size) //nolint:gosec // cryptographic randomness not needed for IP allocation
		for i := range size {
			index := (start + i) % size
			candidate, err := ipamv1.GetIPAddress(pool, index)
			if err != nil {
				continue
			}
			if _, ok := addresses[candidate]; !ok && candidate != "" {
				return candidate, true
			}
		}
		return "", false
	}

	// Sequential allocation (default)
	index := 0
	for {
		candidate, err := ipamv1.GetIPAddress(pool, index)
		if err != nil {
			break
		}
		index++
		if _, ok := addresses[candidate]; !ok && candidate != "" {
			return candidate, true
		}
	}
	return "", false
}

// findIPInPool returns the address that GetIPAddress renders for ip in the
// pool, and true if a scan of the pool from index 0 reaches it. It computes
// the index of ip from the first address of the pool instead of walking the
// pool, so it takes the same time for any pool size. The index can be beyond
// the int range, as in the upper half of an IPv6 /64.
func (m *IPPoolManager) findIPInPool(pool ipamv1.Pool, ip ipamv1.IPAddressStr) (ipamv1.IPAddressStr, bool) {
	// A scan stops at the first index that GetIPAddress rejects, so index 0
	// must work.
	first, err := ipamv1.GetIPAddress(pool, 0)
	if err != nil {
		return "", false
	}
	target := net.ParseIP(string(ip))
	if target == nil {
		return "", false
	}
	// GetIPAddress renders index i as the first address plus i.
	firstInt := new(big.Int).SetBytes(net.ParseIP(string(first)).To16())
	targetInt := new(big.Int).SetBytes(target.To16())
	offset := new(big.Int).Sub(targetInt, firstInt)
	if offset.Sign() < 0 {
		return "", false
	}
	// The indexes that GetIPAddress accepts form one range from 0, so a scan
	// reaches ip if its index works. The exception is an IPv6 subnet: it does
	// not contain the IPv4-mapped addresses (::ffff:0:0/96), so a scan stops
	// when it gets to them.
	mappedInt := new(big.Int).SetBytes(net.ParseIP("::ffff:0.0.0.0"))
	if firstInt.Cmp(mappedInt) < 0 && targetInt.Cmp(mappedInt) > 0 {
		gap := new(big.Int).Sub(mappedInt, firstInt)
		if _, err = ipamv1.GetIPAddressBigIndex(pool, gap); err != nil {
			return "", false
		}
	}
	address, err := ipamv1.GetIPAddressBigIndex(pool, offset)
	if err != nil || !m.ipEqual(address, ip) {
		return "", false
	}
	return address, true
}

// formatAddressName renders the name of the IPAddress objects.
func (m *IPPoolManager) formatAddressName(address ipamv1.IPAddressStr) string {
	return strings.TrimRight(m.IPPool.Spec.NamePrefix+"-"+strings.Replace(
		strings.Replace(string(address), ":", "-", -1), ".", "-", -1,
	), "-")
}

// check if IPAddressClaim is stamped with an error.
// Only the Ready condition is checked, wherever it sits in the conditions slice.
func anyErrorInExistingClaim(addressClaim capipamv1.IPAddressClaim) bool {
	condition := meta.FindStatusCondition(addressClaim.Status.Conditions, capipamv1.IPAddressClaimReadyCondition)
	return condition != nil && (condition.Reason == capipamv1.IPAddressClaimReadyAllocationFailedReason ||
		condition.Reason == capipamv1.IPAddressClaimReadyPoolExhaustedReason)
}
