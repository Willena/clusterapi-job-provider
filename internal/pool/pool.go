// Package pool claims and releases JobHosts.
package pool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// ErrNoAvailableHost is returned by Claim when no host matches. The controller sets HostClaimed=False
// reason=NoAvailableHost and requeues.
var ErrNoAvailableHost = errors.New("no available host")

// ErrNoHostSelector is returned by Claim when the machine has no spec.hostSelector (pool mode requires one).
var ErrNoHostSelector = errors.New("pool mode requires spec.hostSelector")

const (
	// maxClaimAttempts bounds the number of list-and-try passes when claims keep conflicting.
	maxClaimAttempts = 5
	// maxMessageLength is the maximum length of JobHost.status.message.
	maxMessageLength = 2048
)

// Claimer claims and releases hosts.
type Claimer struct {
	Client client.Client

	// APIReader reads a single host without going through the cache. Claim uses it to recognize a claim of the
	// machine that the cache does not show yet. It defaults to Client.
	APIReader client.Reader
}

func (c *Claimer) reader() client.Reader {
	if c.APIReader != nil {
		return c.APIReader
	}
	return c.Client
}

// ownClaim returns the host with the given name when it is claimed by the machine, reading it without the cache.
func (c *Claimer) ownClaim(ctx context.Context, m *v1alpha1.JobMachine, name string) (*v1alpha1.JobHost, error) {
	if name == "" {
		return nil, nil
	}
	h := &v1alpha1.JobHost{}
	if err := c.reader().Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: name}, h); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return findClaimed([]v1alpha1.JobHost{*h}, m), nil
}

// EffectivePhase returns the phase of the host, treating an empty phase as Available.
func EffectivePhase(h *v1alpha1.JobHost) v1alpha1.HostPhase {
	if h.Status.Phase == "" {
		return v1alpha1.HostAvailable
	}
	return h.Status.Phase
}

// Get returns the host already claimed by the machine (status.claimRef.uid == machine UID), or nil.
func (c *Claimer) Get(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	hosts, err := c.listHosts(ctx, m.Namespace)
	if err != nil {
		return nil, err
	}
	return findClaimed(hosts, m), nil
}

func findClaimed(hosts []v1alpha1.JobHost, m *v1alpha1.JobMachine) *v1alpha1.JobHost {
	if m.UID == "" {
		return nil
	}
	for i := range hosts {
		h := &hosts[i]
		if h.Status.ClaimRef == nil || h.Status.ClaimRef.UID != m.UID {
			continue
		}
		if h.Status.Phase == v1alpha1.HostClaimed || h.Status.Phase == v1alpha1.HostReleasing {
			return h.DeepCopy()
		}
	}
	return nil
}

func (c *Claimer) listHosts(ctx context.Context, namespace string) ([]v1alpha1.JobHost, error) {
	var list v1alpha1.JobHostList
	if err := c.Client.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing JobHosts: %w", err)
	}
	slices.SortFunc(list.Items, func(a, b v1alpha1.JobHost) int { return cmp.Compare(a.Name, b.Name) })
	return list.Items, nil
}

// Claim is idempotent: if a host is already claimed by this machine it is returned. Otherwise it picks an
// Available host in the machine namespace that matches spec.hostSelector and whose capacity satisfies
// spec.resources, and claims it with an optimistic-concurrency status update (next candidate on conflict).
func (c *Claimer) Claim(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	if m.UID == "" {
		return nil, errors.New("JobMachine has no UID")
	}
	if m.Spec.HostSelector == nil {
		return nil, ErrNoHostSelector
	}
	selector, err := metav1.LabelSelectorAsSelector(m.Spec.HostSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid hostSelector: %w", err)
	}

	// The host list comes from the cache, which may not show the claim made by a previous pass yet: without this
	// check the machine would claim a second host.
	if m.Status.HostRef != nil {
		h, err := c.ownClaim(ctx, m, m.Status.HostRef.Name)
		if err != nil {
			return nil, fmt.Errorf("getting JobHost %s: %w", m.Status.HostRef.Name, err)
		}
		if h != nil {
			return h, nil
		}
	}

	for range maxClaimAttempts {
		hosts, err := c.listHosts(ctx, m.Namespace)
		if err != nil {
			return nil, err
		}
		if h := findClaimed(hosts, m); h != nil {
			return h, nil
		}

		conflicted := false
		for _, candidate := range Candidates(hosts, selector, m.Spec.Resources) {
			claimed := candidate.DeepCopy()
			claimed.Status.Phase = v1alpha1.HostClaimed
			claimed.Status.ClaimRef = &v1alpha1.HostClaimRef{Name: m.Name, UID: m.UID}
			claimed.Status.Message = ""
			err := c.Client.Status().Update(ctx, claimed)
			switch {
			case err == nil:
				return claimed, nil
			case apierrors.IsConflict(err), apierrors.IsNotFound(err):
				// A stale cache makes our own earlier claim look available: do not take another host for it.
				own, oerr := c.ownClaim(ctx, m, candidate.Name)
				if oerr != nil {
					return nil, fmt.Errorf("getting JobHost %s: %w", candidate.Name, oerr)
				}
				if own != nil {
					return own, nil
				}
				conflicted = true
			default:
				return nil, fmt.Errorf("claiming JobHost %s: %w", candidate.Name, err)
			}
		}
		if !conflicted {
			break
		}
	}
	return nil, ErrNoAvailableHost
}

// MarkReleasing sets phase Releasing (keeping claimRef) when delete steps start. Idempotent.
func (c *Claimer) MarkReleasing(ctx context.Context, m *v1alpha1.JobMachine) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h, err := c.Get(ctx, m)
		if err != nil || h == nil || h.Status.Phase != v1alpha1.HostClaimed {
			return err
		}
		h.Status.Phase = v1alpha1.HostReleasing
		return ignoreNotFound(c.Client.Status().Update(ctx, h))
	})
}

// Release is called after the delete steps finished. On success the host goes back to Available and
// claimRef is cleared. On failure it goes to Quarantined (claimRef cleared, message set).
// It is idempotent and a no-op when the machine holds no host.
func (c *Claimer) Release(ctx context.Context, m *v1alpha1.JobMachine, success bool, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h, err := c.Get(ctx, m)
		if err != nil || h == nil {
			return err
		}
		h.Status.ClaimRef = nil
		if success {
			h.Status.Phase = v1alpha1.HostAvailable
			h.Status.Message = ""
		} else {
			h.Status.Phase = v1alpha1.HostQuarantined
			h.Status.Message = truncate("released with failure: " + message)
		}
		return ignoreNotFound(c.Client.Status().Update(ctx, h))
	})
}

func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func truncate(s string) string {
	if len(s) > maxMessageLength {
		return s[:maxMessageLength]
	}
	return s
}

// Candidates returns the hosts that can be claimed, in claim order: not being deleted, phase Available,
// matching the selector and satisfying the requested resources, smallest sufficient capacity first
// (cpu, then memory, then disk; hosts without a dimension sort last), then by name.
func Candidates(hosts []v1alpha1.JobHost, selector labels.Selector, req *v1alpha1.MachineSizing) []*v1alpha1.JobHost {
	var out []*v1alpha1.JobHost
	for i := range hosts {
		h := &hosts[i]
		if !h.DeletionTimestamp.IsZero() || EffectivePhase(h) != v1alpha1.HostAvailable {
			continue
		}
		if !selector.Matches(labels.Set(h.Labels)) {
			continue
		}
		if !Satisfies(h.Spec.Capacity, req) {
			continue
		}
		out = append(out, h)
	}
	slices.SortStableFunc(out, func(a, b *v1alpha1.JobHost) int {
		if c := compareCapacity(a.Spec.Capacity, b.Spec.Capacity); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// RequestsNothing reports whether the sizing requests no cpu, memory or disk.
func RequestsNothing(req *v1alpha1.MachineSizing) bool {
	return req == nil || (req.CPU == nil && req.Memory == nil && req.Disk == nil)
}

// Satisfies reports whether the host capacity satisfies the requested sizing. A host without capacity
// only satisfies a request that asks for nothing. Extra disks are not matched.
func Satisfies(capacity *v1alpha1.HostCapacity, req *v1alpha1.MachineSizing) bool {
	if RequestsNothing(req) {
		return true
	}
	if capacity == nil {
		return false
	}
	return atLeast(capacity.CPU, req.CPU) && atLeast(capacity.Memory, req.Memory) && atLeast(capacity.Disk, req.Disk)
}

func atLeast(have, want *resource.Quantity) bool {
	if want == nil {
		return true
	}
	return have != nil && have.Cmp(*want) >= 0
}

func compareCapacity(a, b *v1alpha1.HostCapacity) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	if c := compareQuantity(a.CPU, b.CPU); c != 0 {
		return c
	}
	if c := compareQuantity(a.Memory, b.Memory); c != 0 {
		return c
	}
	return compareQuantity(a.Disk, b.Disk)
}

// compareQuantity orders nil (undeclared) after any declared quantity.
func compareQuantity(a, b *resource.Quantity) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return a.Cmp(*b)
}
