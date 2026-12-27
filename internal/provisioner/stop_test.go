package provisioner

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gobackto-work/pestilence/internal/tenant"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func stopFixture(t *testing.T) (*fake.FakeDynamicClient, tenant.Spec, []*unstructured.Unstructured) {
	t.Helper()
	s := fullSpec().Normalized()
	bundle, err := tenant.BundleClassified(s)
	if err != nil {
		t.Fatal(err)
	}
	var objs []runtime.Object
	var pods []*unstructured.Unstructured
	for _, c := range bundle {
		m, err := toUnstructuredMap(c.Object)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: m}
		switch u.GetKind() {
		case "Namespace", "PersistentVolumeClaim":
			objs = append(objs, u)
		case "Deployment":
			u.SetUID(types.UID(u.GetName() + "-deployment"))
			rs := stopChild("apps/v1", "ReplicaSet", u, "-rs")
			rs.Object["spec"] = map[string]any{"replicas": int64(1)}
			p := stopChild("v1", "Pod", rs, "-pod")
			if u.GetNamespace() == s.PlatformNamespace {
				at := metav1.Now()
				grace := int64(30)
				p.SetDeletionTimestamp(&at)
				p.SetDeletionGracePeriodSeconds(&grace)
			}
			objs = append(objs, u, rs, p)
			pods = append(pods, p)
		}
	}
	// Cleanup must not depend on whether these workloads would render today.
	s.AgentImage, s.BrokerImage = "", ""
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		podsGVR: "PodList", replicaSetsGVR: "ReplicaSetList", jobsGVR: "JobList",
	}, objs...)
	return client, s, pods
}

func stopChild(apiVersion, kind string, owner *unstructured.Unstructured, suffix string) *unstructured.Unstructured {
	child := &unstructured.Unstructured{}
	child.SetAPIVersion(apiVersion)
	child.SetKind(kind)
	child.SetName(owner.GetName() + suffix)
	child.SetNamespace(owner.GetNamespace())
	child.SetUID(types.UID(child.GetName() + "-uid"))
	child.SetLabels(owner.GetLabels())
	controller := true
	child.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: owner.GetAPIVersion(), Kind: owner.GetKind(), Name: owner.GetName(), UID: owner.GetUID(), Controller: &controller,
	}})
	return child
}

func TestStopComputeScalesOwnersBeforeZeroGraceDeletion(t *testing.T) {
	ctx := context.Background()
	client, s, pods := stopFixture(t)
	want := map[string]types.UID{}
	for _, p := range pods {
		want[p.GetName()] = p.GetUID()
	}
	if err := New(client, "").StopCompute(ctx, s); err != nil {
		t.Fatal(err)
	}
	patches := map[string]int{}
	for _, a := range client.Actions() {
		switch a.GetVerb() {
		case "patch":
			if a.GetResource() != deploymentsGVR && a.GetResource() != replicaSetsGVR {
				t.Fatalf("unexpected patch: %v", a)
			}
			patches[a.GetNamespace()]++
		case "delete":
			d := a.(ktesting.DeleteAction)
			if a.GetResource() != podsGVR || patches[a.GetNamespace()] != 2 {
				t.Fatalf("unexpected delete or owners not scaled: %v", a)
			}
			opts := d.GetDeleteOptions()
			uid := want[d.GetName()]
			if uid == "" || opts.GracePeriodSeconds == nil || *opts.GracePeriodSeconds != 0 ||
				opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != uid {
				t.Fatalf("Pod %s: expected zero grace and UID %s, got %+v", d.GetName(), uid, opts)
			}
			delete(want, d.GetName())
		case "get", "list":
		default:
			t.Fatalf("unexpected action: %v", a)
		}
	}
	if len(want) != 0 {
		t.Fatalf("Pods missed by stop (including graceful deletion): %v", want)
	}
	client.ClearActions()
	if err := New(client, "").StopCompute(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Fatalf("repeat stop changed settled objects: %v", a)
		}
	}
}

func TestStopComputeLeavesPodsWithUnverifiedOwners(t *testing.T) {
	ctx := context.Background()
	client, s, pods := stopFixture(t)
	p := pods[0].DeepCopy()
	p.SetName("unverified")
	p.SetUID("unverified-uid")
	refs := p.GetOwnerReferences()
	refs[0].UID = "different-replicaset-uid"
	p.SetOwnerReferences(refs)
	if _, err := client.Resource(podsGVR).Namespace(p.GetNamespace()).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := New(client, "").StopCompute(ctx, s)
	if err == nil || !strings.Contains(err.Error(), "cannot verify stopped owner of Pod") {
		t.Fatalf("want an ownership error, got %v", err)
	}
	if _, err := client.Resource(podsGVR).Namespace(p.GetNamespace()).Get(ctx, p.GetName(), metav1.GetOptions{}); err != nil {
		t.Fatalf("unverified Pod was not retained: %v", err)
	}
}

func TestStopComputeLeavesPodsWhenOwnerCannotScale(t *testing.T) {
	ctx := context.Background()
	client, s, pods := stopFixture(t)
	denied := fmt.Errorf("cannot scale ReplicaSet")
	client.PrependReactor("patch", "replicasets", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, denied
	})
	err := New(client, "").StopCompute(ctx, s)
	if err == nil || !strings.Contains(err.Error(), denied.Error()) {
		t.Fatalf("want a scale error, got %v", err)
	}
	for _, p := range pods {
		if _, err := client.Resource(podsGVR).Namespace(p.GetNamespace()).Get(ctx, p.GetName(), metav1.GetOptions{}); err != nil {
			t.Fatalf("Pod deleted while its owner could replace it: %v", err)
		}
	}
}

func TestStopComputeDoesNotRetryUIDConflictByName(t *testing.T) {
	ctx := context.Background()
	client, s, pods := stopFixture(t)
	victim := pods[0]
	conflict := apierrors.NewConflict(podsGVR.GroupResource(), victim.GetName(), fmt.Errorf("UID changed"))
	attempts := 0
	client.PrependReactor("delete", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		d := a.(ktesting.DeleteAction)
		if d.GetName() != victim.GetName() {
			return false, nil, nil
		}
		attempts++
		return true, nil, conflict
	})
	if err := New(client, "").StopCompute(ctx, s); !apierrors.IsConflict(err) {
		t.Fatalf("expected UID conflict, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected one delete, got %d", attempts)
	}
}
