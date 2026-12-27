package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gobackto-work/pestilence/internal/tenant"

	batchv1 "k8s.io/api/batch/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var (
	jobsGVR         = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	roleBindingsGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
)

// Remove the broker's grant before scanning Jobs. A request already authorised by
// Kubernetes may still create a Job, so later stop passes must scan again.
func (r *Reconciler) removeBrokerGrant(ctx context.Context, s tenant.Spec) error {
	bindings := r.dyn.Resource(roleBindingsGVR).Namespace(s.Namespace())
	o, err := bindings.Get(ctx, tenant.NameBrokerBind, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get broker grant in %s: %w", s.Namespace(), err)
	}
	var b rbacv1.RoleBinding
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &b); err != nil {
		return fmt.Errorf("read broker grant in %s: %w", s.Namespace(), err)
	}
	if !managedWorkspace(&b, s.Slug) || b.Labels[tenant.LabelComponent] != tenant.ComponentBroker || b.UID == "" ||
		b.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenant.NameBrokerRole}) ||
		len(b.Subjects) != 1 || b.Subjects[0] != (rbacv1.Subject{Kind: "ServiceAccount", Name: s.BrokerServiceAccountName(), Namespace: s.PlatformNamespace}) {
		return fmt.Errorf("cannot verify broker grant in %s", s.Namespace())
	}
	pre := &metav1.Preconditions{UID: &b.UID}
	if b.ResourceVersion != "" {
		pre.ResourceVersion = &b.ResourceVersion
	}
	if err := bindings.Delete(ctx, b.Name, metav1.DeleteOptions{Preconditions: pre}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove broker grant in %s: %w", s.Namespace(), err)
	}
	return nil
}

// SweepWorkerOrphans removes verified terminal worker Pods left by missing Jobs.
// The Job TTL controller can clean Pods whose completed Job is still present.
func (r *Reconciler) SweepWorkerOrphans(ctx context.Context, spec tenant.Spec) error {
	if err := tenant.ValidateSlug(spec.Slug); err != nil {
		return err
	}
	s := spec.Normalized()
	ns, err := r.dyn.Resource(namespaceGVR).Get(ctx, s.Namespace(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get namespace %s: %w", s.Namespace(), err)
	}
	if !managedWorkspace(ns, s.Slug) {
		return fmt.Errorf("cannot verify workspace namespace %s", s.Namespace())
	}
	return r.reconcileWorkers(ctx, s, false)
}

func (r *Reconciler) reconcileWorkers(ctx context.Context, s tenant.Spec, stop bool) error {
	ns := s.Namespace()
	jobs := r.dyn.Resource(jobsGVR).Namespace(ns)
	selector := metav1.ListOptions{LabelSelector: labels.Set{
		tenant.LabelWorkspace: s.Slug,
		tenant.LabelComponent: tenant.ComponentWorker,
	}.String()}
	var quiesced map[types.UID]string
	var errs []error
	if stop {
		var err error
		quiesced, err = quiesceWorkerJobs(ctx, jobs, s, selector)
		errs = append(errs, err)
	}

	pods := r.dyn.Resource(podsGVR).Namespace(ns)
	list, err := pods.List(ctx, selector)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list worker Pods in %s: %w", ns, err))...)
	}
	for i := range list.Items {
		p := &list.Items[i]
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		if !stop && phase != "Succeeded" && phase != "Failed" {
			continue
		}
		owner := verifiedWorkerPod(p, s)
		if owner == nil {
			errs = append(errs, fmt.Errorf("cannot verify worker Pod %s/%s", ns, p.GetName()))
			continue
		}
		if quiesced[owner.UID] != owner.Name {
			orphan, err := workerOrphan(ctx, jobs, s, p, owner, stop)
			errs = append(errs, err)
			if !orphan {
				continue
			}
		}
		errs = append(errs, deletePod(ctx, pods, p, stop))
	}
	return errors.Join(errs...)
}

func quiesceWorkerJobs(ctx context.Context, jobs dynamic.ResourceInterface, s tenant.Spec, selector metav1.ListOptions) (map[types.UID]string, error) {
	list, err := jobs.List(ctx, selector)
	if err != nil {
		return nil, fmt.Errorf("list worker Jobs in %s: %w", s.Namespace(), err)
	}
	quiesced := make(map[types.UID]string)
	var errs []error
	for i := range list.Items {
		job := &list.Items[i]
		if !verifiedWorkerJob(job, s) {
			errs = append(errs, fmt.Errorf("cannot verify worker Job %s/%s", s.Namespace(), job.GetName()))
			continue
		}
		if err := suspendJob(ctx, jobs, job); err != nil {
			errs = append(errs, err)
			continue
		}
		quiesced[job.GetUID()] = job.GetName()
	}
	return quiesced, errors.Join(errs...)
}

func workerOrphan(ctx context.Context, jobs dynamic.ResourceInterface, s tenant.Spec, p *unstructured.Unstructured, owner *metav1.OwnerReference, stop bool) (bool, error) {
	// An owner missing from the label-filtered list may still exist.
	job, err := jobs.Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get owner of worker Pod %s/%s: %w", s.Namespace(), p.GetName(), err)
	}
	if job.GetUID() == "" {
		return false, fmt.Errorf("cannot verify Job identity for worker Pod %s/%s", s.Namespace(), p.GetName())
	}
	if job.GetUID() != owner.UID {
		return true, nil
	}
	if stop || !verifiedWorkerJob(job, s) {
		return false, fmt.Errorf("cannot verify stopped or orphaned worker Pod %s/%s", s.Namespace(), p.GetName())
	}
	return false, nil
}

func workerLabels(l map[string]string, slug string) bool {
	return l[tenant.LabelWorkspace] == slug && l[tenant.LabelComponent] == tenant.ComponentWorker &&
		l[tenant.LabelManagedBy] == tenant.ManagedByScarab
}

func verifiedWorkerJob(job *unstructured.Unstructured, s tenant.Spec) bool {
	l, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "labels")
	sa, _, _ := unstructured.NestedString(job.Object, "spec", "template", "spec", "serviceAccountName")
	manual, _, err := unstructured.NestedBool(job.Object, "spec", "manualSelector")
	selectorUID, _, _ := unstructured.NestedString(job.Object, "spec", "selector", "matchLabels", batchv1.ControllerUidLabel)
	return job.GetNamespace() == s.Namespace() && job.GetUID() != "" && len(job.GetOwnerReferences()) == 0 &&
		strings.HasPrefix(job.GetName(), "worker-") && workerLabels(job.GetLabels(), s.Slug) && workerLabels(l, s.Slug) &&
		sa == tenant.SAWorker && err == nil && !manual && selectorUID == string(job.GetUID())
}

func verifiedWorkerPod(p *unstructured.Unstructured, s tenant.Spec) *metav1.OwnerReference {
	l := p.GetLabels()
	owner := metav1.GetControllerOfNoCopy(p)
	sa, _, _ := unstructured.NestedString(p.Object, "spec", "serviceAccountName")
	if p.GetNamespace() != s.Namespace() || p.GetUID() == "" || !workerLabels(l, s.Slug) || sa != tenant.SAWorker ||
		owner == nil || len(p.GetOwnerReferences()) != 1 || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.UID == "" ||
		!strings.HasPrefix(owner.Name, "worker-") || !strings.HasPrefix(p.GetName(), owner.Name+"-") ||
		l[batchv1.ControllerUidLabel] != string(owner.UID) || l[batchv1.JobNameLabel] != owner.Name {
		return nil
	}
	return owner
}

func suspendJob(ctx context.Context, jobs dynamic.ResourceInterface, job *unstructured.Unstructured) error {
	suspended, _, err := unstructured.NestedBool(job.Object, "spec", "suspend")
	if err != nil {
		return fmt.Errorf("read suspension for Job %s/%s: %w", job.GetNamespace(), job.GetName(), err)
	}
	if suspended {
		return nil
	}
	conditions, _, _ := unstructured.NestedSlice(job.Object, "status", "conditions")
	for _, raw := range conditions {
		if c, ok := raw.(map[string]any); ok && c["status"] == "True" && (c["type"] == "Complete" || c["type"] == "Failed") {
			return nil
		}
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": job.GetUID()},
		{"op": "add", "path": "/spec/suspend", "value": true},
	})
	if err != nil {
		return err
	}
	if _, err := jobs.Patch(ctx, job.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("suspend Job %s/%s: %w", job.GetNamespace(), job.GetName(), err)
	}
	return nil
}
