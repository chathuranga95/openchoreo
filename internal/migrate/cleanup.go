// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// CleanupOptions tunes Cleanup.
type CleanupOptions struct {
	// Planes also removes the openchoreo.dev ObservabilityAlertRule CRD from the observability
	// planes. Every binding must have left the legacy phase, since legacy-phase releases apply
	// alert rules of that group.
	Planes bool
	// Force removes the old objects although some have no copy.
	Force bool
	// Releases uninstalls the releases left in the relocated namespaces and deletes them.
	Releases bool
	// Scope, when set, limits the cleanup to the openchoreo.dev alert rules of the selected
	// bindings that left the legacy phase. It needs Planes, and leaves the CRDs, the control
	// plane and the relocated namespaces for an unscoped cleanup.
	Scope Scope
	// Yes runs the steps without asking.
	Yes bool
}

// Cleanup removes the openchoreo.dev objects and CRDs of the control plane once the copies
// took over. The objects' finalizers are removed first, so that nothing acts on their
// deletion, and they are deleted with their dependents orphaned.
func (m *Migrator) Cleanup(ctx context.Context, opts CleanupOptions) error {
	if !opts.Scope.IsZero() {
		if !opts.Planes || opts.Releases {
			return fmt.Errorf("a scoped cleanup removes only the openchoreo.dev alert rules of its bindings: pass --planes, and not --releases")
		}
		return m.cleanupPlanes(ctx, opts.Scope)
	}
	if !opts.Force {
		if err := m.verifyCopies(ctx); err != nil {
			return err
		}
	}
	var relocated []oldNamespace
	if opts.Releases {
		var err error
		if relocated, err = m.planCleanupRelocated(ctx); err != nil {
			return err
		}
		m.printf("after it removes the openchoreo.dev objects and CRDs, cleanup runs these steps:")
		m.printCleanupSteps(relocated)
		if !m.opts.DryRun {
			if err := m.review(opts.Yes, "Type yes to run cleanup, or no to stop:", nil); err != nil {
				return err
			}
		}
	}
	if err := m.removeFreezePolicy(ctx); err != nil {
		return err
	}
	if err := m.removeLegacyWebhooks(ctx); err != nil {
		return err
	}
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		for i := range items {
			if err := m.removeLegacyObject(ctx, m.cp, &items[i]); err != nil {
				return fmt.Errorf("%s %s: %w", kind.Kind, objectKey(&items[i]), err)
			}
		}
		m.printf("removed %d %s", len(items), kind.Plural+"."+openchoreov1alpha1.LegacyGroupVersion.Group)
	}
	for _, kind := range kinds {
		if err := m.deleteCRD(ctx, m.cp, kind.Plural+"."+openchoreov1alpha1.LegacyGroupVersion.Group); err != nil {
			return err
		}
	}
	if opts.Planes {
		if err := m.cleanupPlanes(ctx, Scope{}); err != nil {
			return err
		}
	}
	if err := m.forgetRollback(ctx); err != nil {
		return err
	}
	if opts.Releases {
		return m.cleanupRelocated(ctx, relocated)
	}
	return nil
}

// forgetRollback removes what relocate recorded for rollback, which cleanup ends the chance of:
// the parentRefs of the old releases' routes and the claims of carried volumes.
func (m *Migrator) forgetRollback(ctx context.Context) error {
	if err := m.forgetParentRefs(ctx); err != nil {
		return err
	}
	pvs := &corev1.PersistentVolumeList{}
	if err := m.cp.List(ctx, pvs); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationOriginalClaim: nil},
	}})
	if err != nil {
		return err
	}
	for i := range pvs.Items {
		if _, ok := pvs.Items[i].Annotations[annotationOriginalClaim]; !ok || m.opts.DryRun {
			continue
		}
		if err := m.cp.Patch(ctx, &pvs.Items[i], client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("volume %s: %w", pvs.Items[i].Name, err)
		}
	}
	return nil
}

// oldNamespace is a relocated namespace: the old plane releases cleanup uninstalls from it, and,
// when kept is set, why the namespace stays.
type oldNamespace struct {
	name      string
	uninstall []helmRelease
	kept      string
}

// planCleanupRelocated lists the relocated namespaces, the control plane's last, with the old
// plane releases to uninstall. Other releases stay, and so does a namespace that holds them. A
// namespace that holds gateways stays with its plane release, which manages them, until a later
// release moves the gateways. The old control plane namespace also stays, with its plane
// release, while an agent outside the relocated namespaces, such as the workflow plane's, still
// connects to its cluster gateway.
func (m *Migrator) planCleanupRelocated(ctx context.Context) ([]oldNamespace, error) {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	froms := make([]string, 0, len(moved))
	for from := range moved {
		froms = append(froms, from)
	}
	sort.Slice(froms, func(i, j int) bool {
		if (froms[i] == m.opts.ControlPlaneNamespace) != (froms[j] == m.opts.ControlPlaneNamespace) {
			return froms[j] == m.opts.ControlPlaneNamespace
		}
		return froms[i] < froms[j]
	})
	helm := m.helm()
	out := make([]oldNamespace, 0, len(froms))
	for _, from := range froms {
		ns := oldNamespace{name: from}
		gateways, err := m.gatewaysIn(ctx, from)
		if err != nil {
			return nil, err
		}
		if len(gateways) > 0 {
			names := make([]string, len(gateways))
			for i := range gateways {
				names[i] = gateways[i].GetName()
			}
			ns.kept = "its plane release manages the gateways " + strings.Join(names, ", ") + ", which the routes still use"
		}
		if ns.kept == "" && from == m.opts.ControlPlaneNamespace {
			agents, err := m.agentsOutside(ctx, moved)
			if err != nil {
				return nil, err
			}
			if len(agents) > 0 {
				ns.kept = "the cluster agents in " + strings.Join(agents, ", ") + " still connect to its plane release"
			}
		}
		if ns.kept == "" {
			releases, err := helm.releases(ctx, from)
			if err != nil {
				return nil, err
			}
			var stays []string
			for _, r := range releases {
				if planeChart("openchoreo-", r.Chart) {
					ns.uninstall = append(ns.uninstall, r)
				} else {
					stays = append(stays, r.Name)
				}
			}
			if len(stays) > 0 {
				ns.kept = "the releases " + strings.Join(stays, ", ") + " stay in it"
			}
		}
		out = append(out, ns)
	}
	return out, nil
}

func (m *Migrator) printCleanupSteps(namespaces []oldNamespace) {
	helm := m.helm()
	var steps []step
	for _, ns := range namespaces {
		for _, r := range ns.uninstall {
			steps = append(steps, step{argv: helm.command(helm.uninstallArgs(r)...)})
		}
		if ns.kept == "" {
			steps = append(steps, step{text: "delete namespace " + ns.name})
		}
	}
	m.printSteps(steps)
	for _, ns := range namespaces {
		if ns.kept != "" {
			m.printf("  %s stays: %s", ns.name, ns.kept)
		}
	}
}

// cleanupRelocated uninstalls the old plane releases of the relocated namespaces, and deletes the
// namespaces that hold nothing else.
func (m *Migrator) cleanupRelocated(ctx context.Context, namespaces []oldNamespace) error {
	if m.opts.DryRun {
		return nil
	}
	helm := m.helm()
	for _, ns := range namespaces {
		for _, r := range ns.uninstall {
			m.printf("uninstalling release %s/%s", ns.name, r.Name)
			if err := helm.uninstall(ctx, r); err != nil {
				return err
			}
		}
		if ns.kept != "" {
			if err := m.dropStaleAllowPolicies(ctx, ns.name); err != nil {
				return err
			}
			m.printf("kept %s: %s", ns.name, ns.kept)
			continue
		}
		m.printf("deleting namespace %s", ns.name)
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns.name}})); err != nil {
			return err
		}
	}
	return nil
}

// dropStaleAllowPolicies deletes the allow policies of ns whose policy is gone, such as with the
// old plane release: alone, an allow policy would isolate the pods it selects.
func (m *Migrator) dropStaleAllowPolicies(ctx context.Context, ns string) error {
	policies, err := m.allowPolicies(ctx, ns)
	if err != nil {
		return err
	}
	for i := range policies {
		p := &policies[i]
		err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: p.Annotations[annotationAdmitsFor]}, &networkingv1.NetworkPolicy{})
		if !apierrors.IsNotFound(err) {
			if err != nil {
				return err
			}
			continue
		}
		m.printf("deleting network policy %s/%s, as network policy %s is gone", ns, p.Name, p.Annotations[annotationAdmitsFor])
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, p)); err != nil {
			return err
		}
	}
	return nil
}

// agentsOutside lists the namespaces, other than the relocated ones and their replacements,
// that run a cluster agent.
func (m *Migrator) agentsOutside(ctx context.Context, moved map[string]string) ([]string, error) {
	known := map[string]bool{}
	for from, to := range moved {
		known[from], known[to] = true, true
	}
	list := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, list, client.MatchingLabels{labelComponent: "cluster-agent"}); err != nil {
		return nil, err
	}
	var out []string
	for _, d := range list.Items {
		if !known[d.Namespace] {
			out = append(out, d.Namespace)
		}
	}
	sort.Strings(out)
	return out, nil
}

// verifyCopies fails when an old object has no copy.
func (m *Migrator) verifyCopies(ctx context.Context) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	var missing []string
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		for i := range items {
			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(kind.newGVK())
			err := m.cp.Get(ctx, client.ObjectKeyFromObject(&items[i]), current)
			if apierrors.IsNotFound(err) {
				missing = append(missing, kind.Kind+" "+objectKey(&items[i]))
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("objects have no copy, run copy again first: %s", strings.Join(missing, ", "))
	}
	return nil
}

// removeLegacyObject removes the finalizers of an old object and deletes it, orphaning its
// dependents.
func (m *Migrator) removeLegacyObject(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	if m.opts.DryRun {
		return nil
	}
	if len(obj.GetFinalizers()) > 0 {
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"finalizers": nil}})
		if err != nil {
			return err
		}
		if err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("remove finalizers: %w", err)
		}
	}
	if obj.GetDeletionTimestamp() != nil {
		return nil
	}
	if err := c.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationOrphan)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}

func (m *Migrator) deleteCRD(ctx context.Context, c client.Client, name string) error {
	m.printf("deleting CRD %s", name)
	if m.opts.DryRun {
		return nil
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete CRD %s: %w", name, err)
	}
	return nil
}

// cleanupPlanes removes the openchoreo.dev ObservabilityAlertRules of the bindings a scope
// selects from the observability planes their environments use. An unscoped cleanup removes
// every such rule and the CRD, and needs every binding out of the legacy phase. A scoped one
// removes the rules of the bindings that left it, by the release that applied them.
func (m *Migrator) cleanupPlanes(ctx context.Context, scope Scope) error {
	bindings, err := m.selectBindings(ctx, scope)
	if err != nil {
		return err
	}
	var legacy []string
	planes := map[string]client.Client{}
	releaseUIDs := map[string][]string{}
	for _, b := range bindings {
		inLegacy := labelphase.Of(b.obj) == labelphase.Legacy
		if inLegacy {
			legacy = append(legacy, b.String())
		}
		releases, err := m.releasesOf(ctx, b)
		if err != nil {
			return err
		}
		for _, rr := range releases {
			if rr.Spec.TargetPlane != targetPlaneObservability {
				continue
			}
			c, key, err := m.releaseClient(ctx, rr)
			if err != nil {
				return err
			}
			planes[key] = c
			if !inLegacy && labelphase.Of(rr) != labelphase.Legacy {
				releaseUIDs[key] = append(releaseUIDs[key], string(labels.EffectiveUID(rr)))
			}
		}
	}
	if len(legacy) > 0 {
		if scope.IsZero() {
			return fmt.Errorf("bindings are still in the legacy phase, and apply openchoreo.dev alert rules: %s", strings.Join(legacy, ", "))
		}
		m.printf("left the alert rules of the bindings still in the legacy phase: %s", strings.Join(legacy, ", "))
	}
	gvk := openchoreov1alpha1.LegacyGroupVersion.WithKind("ObservabilityAlertRuleList")
	uidKey := labels.Legacy(labels.LabelKeyRenderedReleaseUID)
	keys := make([]string, 0, len(planes))
	for key := range planes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		c := planes[key]
		var listOpts []client.ListOption
		if !scope.IsZero() {
			if len(releaseUIDs[key]) == 0 {
				continue
			}
			req, err := k8slabels.NewRequirement(uidKey, selection.In, releaseUIDs[key])
			if err != nil {
				return err
			}
			listOpts = append(listOpts, client.MatchingLabelsSelector{Selector: k8slabels.NewSelector().Add(*req)})
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk)
		if err := c.List(ctx, list, listOpts...); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list alert rules on %s: %w", key, err)
		}
		for i := range list.Items {
			if err := m.removeLegacyObject(ctx, c, &list.Items[i]); err != nil {
				return fmt.Errorf("ObservabilityAlertRule %s on %s: %w", objectKey(&list.Items[i]), key, err)
			}
		}
		m.printf("removed %d openchoreo.dev alert rules on %s", len(list.Items), key)
		if scope.IsZero() {
			if err := m.deleteCRD(ctx, c, "observabilityalertrules."+openchoreov1alpha1.LegacyGroupVersion.Group); err != nil {
				return err
			}
		}
	}
	return nil
}
