package pool

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const ns = "default"

func newClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.JobHost{}, &v1alpha1.JobMachine{}).
		WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func capacity(cpu, mem, disk string) *v1alpha1.HostCapacity {
	c := &v1alpha1.HostCapacity{}
	if cpu != "" {
		c.CPU = q(cpu)
	}
	if mem != "" {
		c.Memory = q(mem)
	}
	if disk != "" {
		c.Disk = q(disk)
	}
	return c
}

func host(name string, lbls map[string]string, c *v1alpha1.HostCapacity, phase v1alpha1.HostPhase) *v1alpha1.JobHost {
	return &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls},
		Spec:       v1alpha1.JobHostSpec{Capacity: c},
		Status:     v1alpha1.JobHostStatus{Phase: phase},
	}
}

var pl = map[string]string{"pool": "a"}

func machine(name string, res *v1alpha1.MachineSizing) *v1alpha1.JobMachine {
	return &v1alpha1.JobMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec: v1alpha1.JobMachineSpec{
			HostSelector: &metav1.LabelSelector{MatchLabels: pl},
			Resources:    res,
		},
	}
}

func getHost(t *testing.T, c client.Client, name string) *v1alpha1.JobHost {
	t.Helper()
	h := &v1alpha1.JobHost{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestGetNone(t *testing.T) {
	c := newClient(t, nil, host("h1", pl, nil, ""))
	h, err := (&Claimer{Client: c}).Get(context.Background(), machine("m1", nil))
	if err != nil || h != nil {
		t.Fatalf("got %v, %v", h, err)
	}
}

func TestClaimBasicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""), host("h2", pl, nil, v1alpha1.HostAvailable))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)

	h, err := cl.Claim(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "h1" || h.Status.Phase != v1alpha1.HostClaimed || h.Status.ClaimRef.UID != m.UID || h.Status.ClaimRef.Name != "m1" {
		t.Fatalf("unexpected host %+v", h.Status)
	}
	stored := getHost(t, c, "h1")
	if stored.Status.Phase != v1alpha1.HostClaimed || stored.Status.ClaimRef.UID != m.UID {
		t.Fatalf("not stored: %+v", stored.Status)
	}

	again, err := cl.Claim(ctx, m)
	if err != nil || again.Name != "h1" {
		t.Fatalf("re-claim: %v %v", again, err)
	}
	if getHost(t, c, "h2").Status.Phase != v1alpha1.HostAvailable {
		t.Fatal("second host must stay untouched")
	}
	got, err := cl.Get(ctx, m)
	if err != nil || got == nil || got.Name != "h1" {
		t.Fatalf("Get: %v %v", got, err)
	}

	// A second machine gets the other host, then nothing is left.
	h2, err := cl.Claim(ctx, machine("m2", nil))
	if err != nil || h2.Name != "h2" {
		t.Fatalf("m2: %v %v", h2, err)
	}
	if _, err := cl.Claim(ctx, machine("m3", nil)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("expected ErrNoAvailableHost, got %v", err)
	}
}

func TestClaimRequiresSelector(t *testing.T) {
	m := machine("m1", nil)
	m.Spec.HostSelector = nil
	_, err := (&Claimer{Client: newClient(t, nil, host("h1", pl, nil, ""))}).Claim(context.Background(), m)
	if !errors.Is(err, ErrNoHostSelector) {
		t.Fatalf("got %v", err)
	}
}

func TestClaimInvalidSelector(t *testing.T) {
	m := machine("m1", nil)
	m.Spec.HostSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus"}}}
	_, err := (&Claimer{Client: newClient(t, nil)}).Claim(context.Background(), m)
	if err == nil || errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
}

func TestClaimSelector(t *testing.T) {
	c := newClient(t, nil,
		host("a-other", map[string]string{"pool": "b"}, nil, ""),
		host("b-nolabel", nil, nil, ""),
		host("c-match", map[string]string{"pool": "a", "x": "y"}, nil, ""),
	)
	h, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if err != nil || h.Name != "c-match" {
		t.Fatalf("got %v %v", h, err)
	}

	m := machine("m2", nil)
	m.Spec.HostSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "pool", Operator: metav1.LabelSelectorOpIn, Values: []string{"b", "z"}},
	}}
	h, err = (&Claimer{Client: c}).Claim(context.Background(), m)
	if err != nil || h.Name != "a-other" {
		t.Fatalf("got %v %v", h, err)
	}
}

func TestClaimSkipsUnavailable(t *testing.T) {
	deleting := host("deleting", pl, nil, "")
	deleting.Finalizers = []string{"test/keep"}
	c := newClient(t, nil,
		deleting,
		host("claimed", pl, nil, v1alpha1.HostClaimed),
		host("releasing", pl, nil, v1alpha1.HostReleasing),
		host("quarantined", pl, nil, v1alpha1.HostQuarantined),
	)
	if err := c.Delete(context.Background(), deleting); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
}

func TestCapacityMatching(t *testing.T) {
	sizing := func(cpu, mem, disk string) *v1alpha1.MachineSizing {
		s := &v1alpha1.MachineSizing{}
		if cpu != "" {
			s.CPU = q(cpu)
		}
		if mem != "" {
			s.Memory = q(mem)
		}
		if disk != "" {
			s.Disk = q(disk)
		}
		return s
	}
	tests := []struct {
		name string
		host *v1alpha1.HostCapacity
		req  *v1alpha1.MachineSizing
		want bool
	}{
		{"no capacity, nil resources", nil, nil, true},
		{"no capacity, empty resources", nil, &v1alpha1.MachineSizing{}, true},
		{"no capacity, only extraDisks and nodeInfo", nil, &v1alpha1.MachineSizing{
			ExtraDisks: []v1alpha1.DiskSpec{{Name: "etcd", Size: *q("50Gi")}}, NodeInfo: &v1alpha1.NodeInfo{Architecture: "amd64"},
		}, true},
		{"no capacity, cpu requested", nil, sizing("1", "", ""), false},
		{"no capacity, disk requested", nil, sizing("", "", "1Gi"), false},
		{"capacity, nil resources", capacity("2", "4Gi", "10Gi"), nil, true},
		{"capacity, exact", capacity("4", "8Gi", "100Gi"), sizing("4", "8Gi", "100Gi"), true},
		{"capacity bigger", capacity("8", "32Gi", "200Gi"), sizing("4", "16Gi", "80Gi"), true},
		{"cpu too small", capacity("2", "32Gi", "200Gi"), sizing("4", "16Gi", "80Gi"), false},
		{"memory too small", capacity("8", "8Gi", "200Gi"), sizing("4", "16Gi", "80Gi"), false},
		{"disk too small", capacity("8", "32Gi", "50Gi"), sizing("4", "16Gi", "80Gi"), false},
		{"only cpu requested, others ignored", capacity("4", "1Gi", "1Gi"), sizing("4", "", ""), true},
		{"host misses requested dimension", capacity("8", "", "200Gi"), sizing("4", "1Gi", ""), false},
		{"host misses unrequested dimension", capacity("8", "", ""), sizing("4", "", ""), true},
		{"empty capacity, resources requested", &v1alpha1.HostCapacity{}, sizing("1", "", ""), false},
		{"empty capacity, nothing requested", &v1alpha1.HostCapacity{}, nil, true},
		{"mixed units", capacity("4", "16384Mi", "100G"), sizing("4", "16Gi", "90G"), true},
		{"unit boundary", capacity("4", "16000Mi", "100G"), sizing("4", "16Gi", "90G"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Satisfies(tc.host, tc.req); got != tc.want {
				t.Fatalf("Satisfies = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimMixedPool(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil,
		host("a-nocap", pl, nil, ""),
		host("b-small", pl, capacity("2", "4Gi", "50Gi"), ""),
		host("c-large", pl, capacity("8", "32Gi", "200Gi"), ""),
	)
	cl := &Claimer{Client: c}

	large := &v1alpha1.MachineSizing{CPU: q("4"), Memory: q("16Gi"), Disk: q("80Gi")}
	h, err := cl.Claim(ctx, machine("big", large))
	if err != nil || h.Name != "c-large" {
		t.Fatalf("large machine: %v %v", h, err)
	}
	// Only the host without capacity and the small one are left: a large machine must not get them.
	if _, err := cl.Claim(ctx, machine("big2", large)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("expected no host, got %v", err)
	}
	// A machine without resources can use the best fitting host: small before no-capacity.
	h, err = cl.Claim(ctx, machine("plain", nil))
	if err != nil || h.Name != "b-small" {
		t.Fatalf("plain machine: %v %v", h, err)
	}
	h, err = cl.Claim(ctx, machine("plain2", nil))
	if err != nil || h.Name != "a-nocap" {
		t.Fatalf("plain2 machine: %v %v", h, err)
	}
}

func TestClaimBestFitOrder(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil,
		host("z-8-32-200", pl, capacity("8", "32Gi", "200Gi"), ""),
		host("y-4-16-100", pl, capacity("4", "16Gi", "100Gi"), ""),
		host("x-4-16-80", pl, capacity("4", "16Gi", "80Gi"), ""),
		host("w-4-8-500", pl, capacity("4", "8Gi", "500Gi"), ""),
		host("v-4-8-500-dup", pl, capacity("4", "8Gi", "500Gi"), ""),
		host("u-2-64-1000", pl, capacity("2", "64Gi", "1000Gi"), ""),
	)
	cl := &Claimer{Client: c}
	req := &v1alpha1.MachineSizing{CPU: q("3")}
	want := []string{"v-4-8-500-dup", "w-4-8-500", "x-4-16-80", "y-4-16-100", "z-8-32-200"}
	for i, name := range want {
		h, err := cl.Claim(ctx, machine("m"+string(rune('a'+i)), req))
		if err != nil || h.Name != name {
			t.Fatalf("claim %d: got %v %v, want %s", i, h, err, name)
		}
	}
	if _, err := cl.Claim(ctx, machine("last", req)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
}

func TestClaimConflictTriesNextCandidate(t *testing.T) {
	var attempts []string
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			attempts = append(attempts, obj.GetName())
			if obj.GetName() == "h1" {
				return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "jobhosts"}, "h1", errors.New("boom"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""), host("h2", pl, nil, ""))
	h, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if err != nil || h.Name != "h2" {
		t.Fatalf("got %v %v", h, err)
	}
	if len(attempts) != 2 || attempts[0] != "h1" || attempts[1] != "h2" {
		t.Fatalf("attempts: %v", attempts)
	}
}

// staleListClient serves the host list as it was before the claim (the cache lags) while single reads are fresh.
func staleListClient(stale []v1alpha1.JobHost, fresh client.Client) client.WithWatch {
	return interceptor.NewClient(fresh.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			l, ok := list.(*v1alpha1.JobHostList)
			if !ok {
				return c.List(ctx, list, opts...)
			}
			l.Items = append([]v1alpha1.JobHost(nil), stale...)
			return nil
		},
	})
}

func TestClaimUsesHostRefWhenTheCacheIsStale(t *testing.T) {
	ctx := context.Background()
	fresh := newClient(t, nil, host("h1", pl, nil, ""), host("h2", pl, nil, ""))
	m := machine("m1", nil)
	stale := []v1alpha1.JobHost{*getHost(t, fresh, "h1"), *getHost(t, fresh, "h2")}

	first, err := (&Claimer{Client: fresh}).Claim(ctx, m)
	if err != nil || first.Name != "h1" {
		t.Fatalf("got %v %v", first, err)
	}
	m.Status.HostRef = &corev1.LocalObjectReference{Name: first.Name}

	// The cache still lists both hosts as available.
	cl := &Claimer{Client: staleListClient(stale, fresh), APIReader: fresh}
	h, err := cl.Claim(ctx, m)
	if err != nil || h.Name != "h1" {
		t.Fatalf("got %v %v, want the host already claimed", h, err)
	}
	if got := getHost(t, fresh, "h2").Status.Phase; got != "" && got != v1alpha1.HostAvailable {
		t.Fatalf("h2 must stay available, phase = %q", got)
	}
}

func TestClaimConflictOnOwnClaimDoesNotTakeAnotherHost(t *testing.T) {
	// The cache does not show the claim yet and the machine has no hostRef (its status patch failed).
	ctx := context.Background()
	fresh := newClient(t, nil, host("h1", pl, nil, ""), host("h2", pl, nil, ""))
	m := machine("m1", nil)
	stale := []v1alpha1.JobHost{*getHost(t, fresh, "h1"), *getHost(t, fresh, "h2")}
	if _, err := (&Claimer{Client: fresh}).Claim(ctx, m); err != nil {
		t.Fatal(err)
	}

	withConflict := interceptor.NewClient(staleListClient(stale, fresh), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if obj.GetName() == "h1" {
				return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "jobhosts"}, "h1", errors.New("stale"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	h, err := (&Claimer{Client: withConflict, APIReader: fresh}).Claim(ctx, m)
	if err != nil || h.Name != "h1" {
		t.Fatalf("got %v %v, want h1", h, err)
	}
	if got := getHost(t, fresh, "h2").Status; got.ClaimRef != nil {
		t.Fatalf("h2 must not be claimed: %+v", got)
	}
}

func TestClaimConflictOnEveryCandidateGivesUp(t *testing.T) {
	var n atomic.Int32
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			n.Add(1)
			return apierrors.NewConflict(schema.GroupResource{Resource: "jobhosts"}, obj.GetName(), errors.New("boom"))
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""))
	_, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
	if n.Load() != maxClaimAttempts {
		t.Fatalf("attempts = %d", n.Load())
	}
}

func TestClaimConflictThenSuccessOnRelist(t *testing.T) {
	var n atomic.Int32
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if n.Add(1) == 1 {
				return apierrors.NewConflict(schema.GroupResource{Resource: "jobhosts"}, obj.GetName(), errors.New("boom"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""))
	h, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if err != nil || h.Name != "h1" {
		t.Fatalf("got %v %v", h, err)
	}
}

func TestClaimRealConflict(t *testing.T) {
	// The host changes between the list and the update: the stale resourceVersion must be rejected.
	ctx := context.Background()
	var once sync.Once
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			once.Do(func() {
				// Another actor claims h1 right before our update.
				other := &v1alpha1.JobHost{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), other); err != nil {
					t.Error(err)
					return
				}
				other.Status.Phase = v1alpha1.HostClaimed
				other.Status.ClaimRef = &v1alpha1.HostClaimRef{Name: "other", UID: "uid-other"}
				if err := c.Status().Update(ctx, other); err != nil {
					t.Error(err)
				}
			})
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""), host("h2", pl, nil, ""))
	h, err := (&Claimer{Client: c}).Claim(ctx, machine("m1", nil))
	if err != nil || h.Name != "h2" {
		t.Fatalf("got %v %v", h, err)
	}
	if got := getHost(t, c, "h1").Status.ClaimRef; got == nil || got.UID != "uid-other" {
		t.Fatalf("h1 must keep the other claim: %+v", got)
	}
}

func TestClaimOtherErrorIsReturned(t *testing.T) {
	boom := errors.New("boom")
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return boom
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""))
	_, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestClaimClearsMessage(t *testing.T) {
	h1 := host("h1", pl, nil, v1alpha1.HostAvailable)
	h1.Status.Message = "old"
	c := newClient(t, nil, h1)
	h, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil))
	if err != nil || h.Status.Message != "" || getHost(t, c, "h1").Status.Message != "" {
		t.Fatalf("got %+v %v", h, err)
	}
}

func TestMarkReleasing(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)

	// No-op without a host.
	if err := cl.MarkReleasing(ctx, m); err != nil {
		t.Fatal(err)
	}
	if getHost(t, c, "h1").Status.Phase != "" {
		t.Fatal("untouched host must stay as is")
	}

	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := cl.MarkReleasing(ctx, m); err != nil {
			t.Fatal(err)
		}
		h := getHost(t, c, "h1")
		if h.Status.Phase != v1alpha1.HostReleasing || h.Status.ClaimRef == nil || h.Status.ClaimRef.UID != m.UID {
			t.Fatalf("got %+v", h.Status)
		}
	}
	// Still found by Get, never claimable by others.
	if h, err := cl.Get(ctx, m); err != nil || h == nil {
		t.Fatalf("Get: %v %v", h, err)
	}
	if _, err := cl.Claim(ctx, machine("m2", nil)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
	// Claim by the same machine while Releasing still returns the host.
	if h, err := cl.Claim(ctx, m); err != nil || h.Name != "h1" {
		t.Fatalf("got %v %v", h, err)
	}
}

func TestMarkReleasingRetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	var n atomic.Int32
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if obj.GetName() == "h1" && obj.(*v1alpha1.JobHost).Status.Phase == v1alpha1.HostReleasing && n.Add(1) == 1 {
				return apierrors.NewConflict(schema.GroupResource{Resource: "jobhosts"}, "h1", errors.New("boom"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	c := newClient(t, funcs, host("h1", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)
	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.MarkReleasing(ctx, m); err != nil {
		t.Fatal(err)
	}
	if getHost(t, c, "h1").Status.Phase != v1alpha1.HostReleasing || n.Load() != 2 {
		t.Fatal("expected a retry that succeeded")
	}
}

func TestReleaseSuccess(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)
	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.MarkReleasing(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, m, true, "ignored"); err != nil {
		t.Fatal(err)
	}
	h := getHost(t, c, "h1")
	if h.Status.Phase != v1alpha1.HostAvailable || h.Status.ClaimRef != nil || h.Status.Message != "" {
		t.Fatalf("got %+v", h.Status)
	}
	// Idempotent no-op, and the host can be claimed again, by someone else.
	if err := cl.Release(ctx, m, true, ""); err != nil {
		t.Fatal(err)
	}
	if h, err := cl.Claim(ctx, machine("m2", nil)); err != nil || h.Name != "h1" {
		t.Fatalf("got %v %v", h, err)
	}
	// m1 must not release m2's host.
	if err := cl.Release(ctx, m, false, "late"); err != nil {
		t.Fatal(err)
	}
	if h := getHost(t, c, "h1"); h.Status.Phase != v1alpha1.HostClaimed || h.Status.ClaimRef.UID != "uid-m2" {
		t.Fatalf("got %+v", h.Status)
	}
}

func TestReleaseWithoutMarkReleasing(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)
	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, m, true, ""); err != nil {
		t.Fatal(err)
	}
	if getHost(t, c, "h1").Status.Phase != v1alpha1.HostAvailable {
		t.Fatal("expected Available")
	}
}

func TestReleaseFailureQuarantines(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""), host("h2", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)
	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, m, false, "reset step failed"); err != nil {
		t.Fatal(err)
	}
	h := getHost(t, c, "h1")
	if h.Status.Phase != v1alpha1.HostQuarantined || h.Status.ClaimRef != nil || h.Status.Message != "released with failure: reset step failed" {
		t.Fatalf("got %+v", h.Status)
	}
	if got, err := cl.Get(ctx, m); err != nil || got != nil {
		t.Fatalf("Get after release: %v %v", got, err)
	}

	// Quarantined hosts are never claimed again, even when nothing else is left.
	if h2, err := cl.Claim(ctx, machine("m2", nil)); err != nil || h2.Name != "h2" {
		t.Fatalf("got %v %v", h2, err)
	}
	if _, err := cl.Claim(ctx, machine("m3", nil)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
	if getHost(t, c, "h1").Status.Phase != v1alpha1.HostQuarantined {
		t.Fatal("quarantine must stick")
	}
}

func TestReleaseFailureTruncatesMessage(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, nil, host("h1", pl, nil, ""))
	cl := &Claimer{Client: c}
	m := machine("m1", nil)
	if _, err := cl.Claim(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, m, false, strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	if got := len(getHost(t, c, "h1").Status.Message); got != maxMessageLength {
		t.Fatalf("message length = %d", got)
	}
}

func TestReleaseNoHostIsNoop(t *testing.T) {
	c := newClient(t, nil, host("h1", pl, nil, ""))
	if err := (&Claimer{Client: c}).Release(context.Background(), machine("m1", nil), false, "x"); err != nil {
		t.Fatal(err)
	}
	if getHost(t, c, "h1").Status.Phase != "" {
		t.Fatal("untouched host must stay as is")
	}
}

func TestClaimIgnoresOtherNamespaces(t *testing.T) {
	h := host("h1", pl, nil, "")
	h.Namespace = "other"
	c := newClient(t, nil, h)
	if _, err := (&Claimer{Client: c}).Claim(context.Background(), machine("m1", nil)); !errors.Is(err, ErrNoAvailableHost) {
		t.Fatalf("got %v", err)
	}
}

func TestConcurrentClaimsNeverShareAHost(t *testing.T) {
	const hosts, machines = 10, 25
	var objs []client.Object
	for i := range hosts {
		objs = append(objs, host("h"+string(rune('a'+i)), pl, nil, ""))
	}
	c := newClient(t, nil, objs...)
	cl := &Claimer{Client: c}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		byHost  = map[string]string{}
		noHosts int
	)
	for i := range machines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := machine("m"+string(rune('a'+i)), nil)
			h, err := cl.Claim(context.Background(), m)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, ErrNoAvailableHost):
				noHosts++
			case err != nil:
				t.Errorf("claim: %v", err)
			default:
				if prev, dup := byHost[h.Name]; dup {
					t.Errorf("host %s claimed by %s and %s", h.Name, prev, m.Name)
				}
				byHost[h.Name] = m.Name
			}
		}()
	}
	wg.Wait()

	// Each machine either got a unique host or reported none; the stored state agrees with the winners.
	if len(byHost)+noHosts != machines {
		t.Fatalf("claimed %d + none %d != %d", len(byHost), noHosts, machines)
	}
	if len(byHost) == 0 || len(byHost) > hosts {
		t.Fatalf("claimed %d hosts", len(byHost))
	}
	for name, m := range byHost {
		h := getHost(t, c, name)
		if h.Status.Phase != v1alpha1.HostClaimed || h.Status.ClaimRef.Name != m {
			t.Errorf("host %s: %+v, want claimed by %s", name, h.Status, m)
		}
	}
}

func TestCandidatesDeterministic(t *testing.T) {
	hosts := []v1alpha1.JobHost{
		*host("b", pl, capacity("4", "", ""), ""),
		*host("a", pl, capacity("4", "", ""), ""),
		*host("c", pl, capacity("4", "1Gi", ""), ""),
		*host("d", pl, nil, ""),
	}
	sel, _ := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: pl})
	var names []string
	for _, h := range Candidates(hosts, sel, nil) {
		names = append(names, h.Name)
	}
	if got := strings.Join(names, ","); got != "c,a,b,d" {
		t.Fatalf("order = %s", got)
	}
}
