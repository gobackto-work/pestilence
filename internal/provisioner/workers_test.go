package provisioner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gobackto-work/pestilence/internal/tenant"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func workerFixture(spec tenant.Spec, name string) (*unstructured.Unstructured, *unstructured.Unstructured) {
	l := map[string]string{
		tenant.LabelWorkspace: spec.Slug,
		tenant.LabelComponent: tenant.ComponentWorker,
		tenant.LabelManagedBy: tenant.ManagedByScarab,
	}
	job := &unstructured.Unstructured{}
	job.SetAPIVersion("batch/v1")
	job.SetKind("Job")
	job.SetName("worker-" + name)
	job.SetNamespace(spec.Namespace())
	job.SetUID(types.UID("job-" + name))
	job.SetLabels(l)
	job.Object["spec"] = map[string]any{
		"selector": map[string]any{"matchLabels": map[string]any{batchv1.ControllerUidLabel: string(job.GetUID())}},
		"template": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{
				tenant.LabelWorkspace: spec.Slug, tenant.LabelComponent: tenant.ComponentWorker, tenant.LabelManagedBy: tenant.ManagedByScarab,
			}},
			"spec": map[string]any{"serviceAccountName": tenant.SAWorker},
		},
	}
	pod := stopChild("v1", "Pod", job, "-pod")
	l[batchv1.ControllerUidLabel], l[batchv1.JobNameLabel] = string(job.GetUID()), job.GetName()
	pod.SetLabels(l)
	pod.Object["spec"] = map[string]any{"serviceAccountName": tenant.SAWorker}
	pod.Object["status"] = map[string]any{"phase": "Running"}
	return job, pod
}

func seedWorkerObjects(t *testing.T, client *fake.FakeDynamicClient, objs ...*unstructured.Unstructured) {
	t.Helper()
	for _, o := range objs {
		res := podsGVR
		switch o.GetKind() {
		case "Job":
			res = jobsGVR
		case "RoleBinding":
			res = roleBindingsGVR
		}
		if _, err := client.Resource(res).Namespace(o.GetNamespace()).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	client.ClearActions()
}

func brokerGrantFixture(t *testing.T, spec tenant.Spec) *unstructured.Unstructured {
	t.Helper()
	b, err := tenant.BundleClassified(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range b {
		obj, err := toUnstructuredMap(c.Object)
		if err != nil {
			t.Fatal(err)
		}
		o := &unstructured.Unstructured{Object: obj}
		if o.GetKind() == "RoleBinding" && o.GetName() == tenant.NameBrokerBind {
			o.SetUID("broker-grant-uid")
			return o
		}
	}
	t.Fatal("broker RoleBinding missing from workspace bundle")
	return nil
}

func TestStopComputeWithdrawsBrokerGrantAndSuspendsWorkerJobsBeforeDeletingPods(t *testing.T) {
	client, spec, _ := stopFixture(t)
	active, running := workerFixture(spec, "active")
	gracefulJob, graceful := workerFixture(spec, "graceful")
	stamp, grace := metav1.Now(), int64(30)
	graceful.SetDeletionTimestamp(&stamp)
	graceful.SetDeletionGracePeriodSeconds(&grace)
	grant := brokerGrantFixture(t, spec)
	seedWorkerObjects(t, client, grant, active, running, gracefulJob, graceful)
	ctx := context.Background()
	if err := New(client, "").StopCompute(ctx, spec); err != nil {
		t.Fatal(err)
	}
	want := map[string]*unstructured.Unstructured{running.GetName(): running, graceful.GetName(): graceful}
	quiesced := map[string]bool{}
	grantRemoved := false
	for _, a := range client.Actions() {
		switch {
		case a.Matches("delete", "rolebindings"):
			d := a.(ktesting.DeleteAction)
			uid := d.GetDeleteOptions().Preconditions.UID
			grantRemoved = d.GetName() == grant.GetName() && uid != nil && *uid == grant.GetUID()
		case a.Matches("patch", "jobs"):
			if !grantRemoved {
				t.Fatal("worker Jobs were processed before the broker grant was removed")
			}
			patch := a.(ktesting.PatchAction)
			payload := string(patch.GetPatch())
			quiesced[patch.GetName()] = patch.GetPatchType() == types.JSONPatchType &&
				strings.Contains(payload, `"op":"test","path":"/metadata/uid"`) &&
				strings.Contains(payload, `"/spec/suspend","value":true`)
		case a.Matches("delete", "pods"):
			d := a.(ktesting.DeleteAction)
			p := want[d.GetName()]
			if p == nil {
				continue // root agent and broker are tested separately
			}
			opts := d.GetDeleteOptions()
			if !quiesced[p.GetLabels()[batchv1.JobNameLabel]] || opts.Preconditions == nil || opts.Preconditions.UID == nil ||
				*opts.Preconditions.UID != p.GetUID() || opts.GracePeriodSeconds == nil || *opts.GracePeriodSeconds != 0 {
				t.Fatalf("worker Pod %s deleted without suspended owner, zero grace or UID: %+v", p.GetName(), opts)
			}
			delete(want, d.GetName())
		}
	}
	if len(want) != 0 || !grantRemoved {
		t.Fatalf("incomplete stop: remaining worker Pods=%v broker grant removed=%t", want, grantRemoved)
	}
	for _, name := range []string{active.GetName(), gracefulJob.GetName()} {
		job, err := client.Resource(jobsGVR).Namespace(spec.Namespace()).Get(ctx, name, metav1.GetOptions{})
		if err != nil || !verifiedWorkerJob(job, spec) {
			t.Fatalf("Job %s is not retained or verifiable: %v", name, err)
		}
		if suspended, _, err := unstructured.NestedBool(job.Object, "spec", "suspend"); err != nil || !suspended {
			t.Fatalf("Job %s was not suspended: %v", name, err)
		}
	}
}

func TestStopComputeRetainsWorkerPodIfJobCannotSuspend(t *testing.T) {
	client, spec, _ := stopFixture(t)
	job, pod := workerFixture(spec, "blocked")
	seedWorkerObjects(t, client, job, pod)
	denied := errors.New("job suspension denied")
	client.PrependReactor("patch", "jobs", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, denied
	})
	ctx := context.Background()
	if err := New(client, "").StopCompute(ctx, spec); !errors.Is(err, denied) {
		t.Fatalf("expected retryable error, got %v", err)
	}
	if _, err := client.Resource(podsGVR).Namespace(spec.Namespace()).Get(ctx, pod.GetName(), metav1.GetOptions{}); err != nil {
		t.Fatalf("worker Pod with unsuspended owner was not retained: %v", err)
	}
}

func TestSweepWorkerOrphansVerifiesTerminalPodsAndNeverDeletesByNameAlone(t *testing.T) {
	client, spec, _ := stopFixture(t)
	_, running := workerFixture(spec, "still-running")
	_, orphan := workerFixture(spec, "terminal")
	_, unverifiable := workerFixture(spec, "wrong-owner")
	ownedJob, owned := workerFixture(spec, "owned")
	hiddenJob, hidden := workerFixture(spec, "mislabelled-job")
	hiddenJob.SetLabels(nil)
	_, outside := workerFixture(spec, "outside")
	outside.SetNamespace("default")
	for _, p := range []*unstructured.Unstructured{orphan, unverifiable, owned, hidden, outside} {
		p.Object["status"] = map[string]any{"phase": "Succeeded"}
	}
	unverifiable.SetOwnerReferences(nil)
	seedWorkerObjects(t, client, running, orphan, unverifiable, ownedJob, owned, hiddenJob, hidden, outside)
	ctx := context.Background()
	if err := New(client, "").SweepWorkerOrphans(ctx, spec); err == nil ||
		!strings.Contains(err.Error(), unverifiable.GetName()) || !strings.Contains(err.Error(), hidden.GetName()) {
		t.Fatalf("unexpected sweep result: %v", err)
	}
	deletes := 0
	for _, a := range client.Actions() {
		if a.GetVerb() != "delete" {
			continue
		}
		deletes++
		d := a.(ktesting.DeleteAction)
		opts := d.GetDeleteOptions()
		if a.GetResource() != podsGVR || a.GetNamespace() != spec.Namespace() || d.GetName() != orphan.GetName() ||
			opts.GracePeriodSeconds != nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != orphan.GetUID() {
			t.Fatalf("unexpected sweep delete: %+v", d)
		}
	}
	if deletes != 1 {
		t.Fatalf("expected one verified terminal orphan delete, got %d", deletes)
	}
	if _, err := client.Resource(podsGVR).Namespace(spec.Namespace()).Get(ctx, orphan.GetName(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan remained: %v", err)
	}
	for _, p := range []*unstructured.Unstructured{running, unverifiable, owned, hidden, outside} {
		if _, err := client.Resource(podsGVR).Namespace(p.GetNamespace()).Get(ctx, p.GetName(), metav1.GetOptions{}); err != nil {
			t.Fatalf("out-of-scope Pod not retained: %v", err)
		}
	}
}
