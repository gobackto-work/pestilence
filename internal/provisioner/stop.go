package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gobackto-work/pestilence/internal/tenant"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	podsGVR        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

// StopCompute quiesces the broker, root agent and worker Jobs. It retains the
// controllers for ownership checks and does not touch storage. Kubernetes object
// deletion does not confirm process termination.
func (r *Reconciler) StopCompute(ctx context.Context, spec tenant.Spec) error {
	if err := tenant.ValidateSlug(spec.Slug); err != nil {
		return err
	}
	s := spec.Normalized()
	// Use stable workload names even if the configured images are now unset.
	brokerErr := r.stopDeployment(ctx, s.PlatformNamespace, s.BrokerServiceName(), s.Slug, tenant.ComponentBroker)
	// A queued start may not have created the namespace (or granted access in it).
	ns, err := r.dyn.Resource(namespaceGVR).Get(ctx, s.Namespace(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return brokerErr
	}
	if err != nil {
		return errors.Join(brokerErr, fmt.Errorf("get namespace %s: %w", s.Namespace(), err))
	}
	if !managedWorkspace(ns, s.Slug) {
		return errors.Join(brokerErr, fmt.Errorf("cannot verify workspace namespace %s", s.Namespace()))
	}
	return errors.Join(brokerErr,
		r.removeBrokerGrant(ctx, s),
		r.stopDeployment(ctx, s.Namespace(), tenant.NameRootDeployment, s.Slug, tenant.ComponentRoot),
		r.reconcileWorkers(ctx, s, true),
	)
}

func (r *Reconciler) stopDeployment(ctx context.Context, ns, name, slug, component string) error {
	deps := r.dyn.Resource(deploymentsGVR).Namespace(ns)
	d, err := deps.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get Deployment %s/%s: %w", ns, name, err)
	}
	if err == nil {
		if !managedWorkspace(d, slug) || d.GetLabels()[tenant.LabelComponent] != component || d.GetUID() == "" {
			return fmt.Errorf("cannot verify Deployment %s/%s", ns, name)
		}
		if err := scaleToZero(ctx, deps, d); err != nil {
			return err
		}
	}

	selector := metav1.ListOptions{LabelSelector: labels.Set{
		tenant.LabelWorkspace: slug,
		tenant.LabelComponent: component,
	}.String()}
	stopped, setsErr := stopReplicaSets(ctx, r.dyn.Resource(replicaSetsGVR).Namespace(ns), ns, slug, selector, d)
	return errors.Join(setsErr, stopDeploymentPods(ctx, r.dyn.Resource(podsGVR).Namespace(ns), ns, slug, selector, stopped))
}

func stopReplicaSets(ctx context.Context, sets dynamic.ResourceInterface, ns, slug string, selector metav1.ListOptions, d *unstructured.Unstructured) (map[types.UID]string, error) {
	rs, err := sets.List(ctx, selector)
	if err != nil {
		return nil, fmt.Errorf("list ReplicaSets in %s: %w", ns, err)
	}
	var errs []error
	stopped := make(map[types.UID]string)
	for i := range rs.Items {
		set := &rs.Items[i]
		if d == nil || !managedWorkspace(set, slug) || set.GetUID() == "" || !controlledBy(set, "apps/v1", "Deployment", d.GetName(), d.GetUID()) {
			errs = append(errs, fmt.Errorf("cannot verify ReplicaSet %s/%s", ns, set.GetName()))
			continue
		}
		// The ReplicaSet is the immediate Pod owner. Do not wait for the
		// Deployment controller to propagate its scale before stopping it.
		if err := scaleToZero(ctx, sets, set); err != nil {
			errs = append(errs, err)
			continue
		}
		stopped[set.GetUID()] = set.GetName()
	}

	return stopped, errors.Join(errs...)
}

func stopDeploymentPods(ctx context.Context, pods dynamic.ResourceInterface, ns, slug string, selector metav1.ListOptions, stopped map[types.UID]string) error {
	list, err := pods.List(ctx, selector)
	if err != nil {
		return fmt.Errorf("list Pods in %s: %w", ns, err)
	}
	var errs []error
	for i := range list.Items {
		p := &list.Items[i]
		owner := metav1.GetControllerOfNoCopy(p)
		uid := p.GetUID()
		if !managedWorkspace(p, slug) || uid == "" || owner == nil || stopped[owner.UID] == "" ||
			!controlledBy(p, "apps/v1", "ReplicaSet", stopped[owner.UID], owner.UID) {
			errs = append(errs, fmt.Errorf("cannot verify stopped owner of Pod %s/%s", ns, p.GetName()))
			continue
		}
		if err := deletePod(ctx, pods, p, true); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func managedWorkspace(o metav1.Object, slug string) bool {
	l := o.GetLabels()
	return l[tenant.LabelWorkspace] == slug && l[tenant.LabelManagedBy] == tenant.ManagedByValue
}

func controlledBy(o metav1.Object, version, kind, name string, uid types.UID) bool {
	ref := metav1.GetControllerOfNoCopy(o)
	return ref != nil && ref.APIVersion == version && ref.Kind == kind && ref.Name == name && ref.UID == uid
}

func deletePod(ctx context.Context, pods dynamic.ResourceInterface, p *unstructured.Unstructured, stop bool) error {
	uid := p.GetUID()
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	if stop {
		// Shorten an existing graceful deletion as well as starting a new one.
		zero := int64(0)
		opts.GracePeriodSeconds = &zero
	}
	if err := pods.Delete(ctx, p.GetName(), opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Pod %s/%s: %w", p.GetNamespace(), p.GetName(), err)
	}
	return nil
}

func scaleToZero(ctx context.Context, ri dynamic.ResourceInterface, o *unstructured.Unstructured) error {
	replicas, found, err := unstructured.NestedInt64(o.Object, "spec", "replicas")
	if err != nil {
		return fmt.Errorf("read replicas for %s/%s: %w", o.GetNamespace(), o.GetName(), err)
	}
	if found && replicas == 0 {
		return nil
	}
	// Verify identity at write time. A different object may now use the name.
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": o.GetUID()},
		{"op": "add", "path": "/spec/replicas", "value": 0},
	})
	if err != nil {
		return err
	}
	if _, err := ri.Patch(ctx, o.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("scale %s %s/%s to zero: %w", o.GetKind(), o.GetNamespace(), o.GetName(), err)
	}
	return nil
}
