// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

const (
	// annotationRelocatedFrom marks a plane namespace with the namespace it replaces.
	annotationRelocatedFrom = "openriti.dev/relocated-from"
	// annotationService records the type, node ports and external traffic policy of a Service
	// whose node ports were released.
	annotationService = "openriti.dev/migrate-service"
	// annotationOriginalClaim records, on a carried volume, the claim it was carried from.
	annotationOriginalClaim = "openriti.dev/migrate-original-claim"
	// annotationReclaimPolicy records the reclaim policy of a volume while it is carried.
	annotationReclaimPolicy = "openriti.dev/migrate-reclaim-policy"
	// annotationRetry, set to the time, has the controller retry a release now.
	annotationRetry = "openriti.dev/migrate-retry"

	helmReleaseName      = "meta.helm.sh/release-name"
	helmReleaseNamespace = "meta.helm.sh/release-namespace"
	labelManagedBy       = "app.kubernetes.io/managed-by"
	labelComponent       = "app.kubernetes.io/component"

	gatewayCAName = "cluster-gateway-ca"
	// allowPolicyPrefix names the network policies that admit the pods of a new plane namespace
	// to the pods a network policy of the old one isolates.
	allowPolicyPrefix = "openriti-migrate-allow-new-plane"
	// annotationAdmitsFor names the network policy whose pods an allow policy admits to.
	annotationAdmitsFor = "openriti.dev/migrate-admits-for"
	namespaceNameLabel  = "kubernetes.io/metadata.name"
)

const (
	planeControl       = "control-plane"
	planeData          = "data-plane"
	planeObservability = "observability-plane"
	gatewayKind        = "Gateway"
)

// Planes are the planes Relocate moves.
var Planes = []string{planeControl, planeData, planeObservability}

// planeChart reports whether chart is a plane chart: an OpenChoreo one with prefix openchoreo-,
// or an OpenRiti one with prefix openriti-.
func planeChart(prefix, chart string) bool {
	return slices.ContainsFunc(Planes, func(p string) bool { return chart == prefix+p })
}

// planeChartRepo holds the OpenRiti plane charts.
const planeChartRepo = "oci://ghcr.io/openriti/helm-charts"

// RelocateOptions tunes Relocate.
type RelocateOptions struct {
	// Plane is one of Planes.
	Plane string
	// From and To are the plane's namespaces; they default to openchoreo-PLANE and openriti-PLANE.
	From, To string
	// Release is the name the plane chart is installed under; it defaults to openriti-PLANE.
	Release string
	// ValuesDir holds the values file of the plane chart, in a folder named after the new
	// namespace. A file that exists is kept.
	ValuesDir string
	// Force relocates although the control plane is not frozen.
	Force bool
	// Yes runs the steps without asking.
	Yes bool
}

func (o *RelocateOptions) defaults() error {
	if !slices.Contains(Planes, o.Plane) {
		return fmt.Errorf("unknown plane %q: one of %s", o.Plane, strings.Join(Planes, ", "))
	}
	if o.From == "" {
		o.From = "openchoreo-" + o.Plane
	}
	if o.To == "" {
		o.To = "openriti-" + o.Plane
	}
	if o.Release == "" {
		o.Release = "openriti-" + o.Plane
	}
	if o.ValuesDir == "" {
		o.ValuesDir = "openriti-values"
	}
	return nil
}

// valuesPath is the values file of a release in the new namespace.
func (o *RelocateOptions) valuesPath(release string) string {
	return filepath.Join(o.ValuesDir, o.To, release+".yaml")
}

// Relocate moves a plane's namespace: it copies the inputs the operator created, carries the
// volumes of the plane release, and writes the values to install the OpenRiti plane chart with.
// The other releases of the namespace, such as kgateway, community modules or the operator's
// own, stay in it untouched: the new plane reaches them there. It lists its steps first, and
// runs them once the operator confirms.
func (m *Migrator) Relocate(ctx context.Context, opts RelocateOptions) error {
	if err := opts.defaults(); err != nil {
		return err
	}
	if err := m.checkFrozen(ctx, opts.Force); err != nil {
		return err
	}
	helm := m.helm()
	rl, err := m.planRelocation(ctx, helm, opts)
	if err != nil {
		return err
	}
	m.printf("relocating %s to %s", opts.From, opts.To)
	if err := m.reportReferences(ctx, opts.From); err != nil {
		return err
	}
	if err := m.writePlaneValues(ctx, helm, rl); err != nil {
		return err
	}
	m.printRelocation(rl, helm)
	if m.opts.DryRun {
		m.printf("dry run: nothing changed")
		return nil
	}
	if err := m.review(opts.Yes, "Type yes to run the steps, or no to stop:", nil); err != nil {
		return err
	}
	if err := m.prepareRelocation(ctx, rl); err != nil {
		return err
	}
	if err := m.carryVolumes(ctx, rl); err != nil {
		return err
	}
	m.printf("next: install the %s chart:", opts.Release)
	m.printf("  %s", shellJoin(m.planeInstall(helm, rl)))
	if opts.Plane != planeControl {
		m.printf("then: register the plane's new cluster agent")
	}
	return nil
}

// relocation is what Relocate moves.
type relocation struct {
	opts RelocateOptions
	// newCP is the relocated control plane namespace.
	newCP string
	// moves maps old plane namespaces to new ones, for renaming values.
	moves map[string]string
	// plane is the old plane release; stays are the other releases of its namespace.
	plane  *helmRelease
	stays  []helmRelease
	claims []corev1.PersistentVolumeClaim
	// isolating are the network policies of the old namespace that restrict ingress.
	isolating []networkingv1.NetworkPolicy
	// planeFile holds the values to install the OpenRiti plane chart with.
	planeFile *valuesFile
}

func (m *Migrator) planRelocation(ctx context.Context, helm helmCLI, opts RelocateOptions) (*relocation, error) {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	rl := &relocation{opts: opts, newCP: opts.To, moves: map[string]string{}}
	if opts.Plane != planeControl {
		if rl.newCP = moved[m.opts.ControlPlaneNamespace]; rl.newCP == "" {
			return nil, fmt.Errorf("relocate the control plane first")
		}
	}
	for old, cur := range DefaultNamespaces {
		rl.moves[old] = cur
	}
	for old, cur := range moved {
		rl.moves[old] = cur
	}
	rl.moves[opts.From] = opts.To

	releases, err := helm.releases(ctx, opts.From)
	if err != nil {
		return nil, err
	}
	for i := range releases {
		if rl.plane == nil && releases[i].Chart == "openchoreo-"+opts.Plane {
			rl.plane = &releases[i]
			continue
		}
		rl.stays = append(rl.stays, releases[i])
	}
	if rl.plane == nil {
		return nil, fmt.Errorf("%s holds no release of chart openchoreo-%s", opts.From, opts.Plane)
	}
	if rl.claims, err = m.releaseClaims(ctx, opts.From, rl.plane.Name); err != nil {
		return nil, err
	}
	if len(rl.stays) > 0 {
		if rl.isolating, err = m.isolatingPolicies(ctx, opts.From); err != nil {
			return nil, err
		}
	}
	return rl, nil
}

// releaseClaims returns the volume claims of a release: its own, and those of the claim
// templates of its StatefulSets.
func (m *Migrator) releaseClaims(ctx context.Context, ns, release string) ([]corev1.PersistentVolumeClaim, error) {
	sets := &appsv1.StatefulSetList{}
	if err := m.cp.List(ctx, sets, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	var prefixes []string
	for _, s := range sets.Items {
		if s.Annotations[helmReleaseName] != release {
			continue
		}
		for _, t := range s.Spec.VolumeClaimTemplates {
			prefixes = append(prefixes, t.Name+"-"+s.Name+"-")
		}
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := m.cp.List(ctx, claims, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	var out []corev1.PersistentVolumeClaim
	for _, c := range claims.Items {
		fromTemplate := slices.ContainsFunc(prefixes, func(p string) bool {
			ordinal, ok := strings.CutPrefix(c.Name, p)
			return ok && ordinal != "" && strings.Trim(ordinal, "0123456789") == ""
		})
		if c.Annotations[helmReleaseName] == release || fromTemplate {
			out = append(out, c)
		}
	}
	return out, nil
}

func (m *Migrator) printRelocation(rl *relocation, helm helmCLI) {
	if len(rl.stays) > 0 {
		m.printf("releases that stay in %s, untouched; upgrade or replace them as their own documentation says:", rl.opts.From)
		for _, r := range rl.stays {
			m.printf("  %s (chart %s %s)", r.Name, r.Chart, r.Version)
		}
	}
	how := "written now"
	if !rl.planeFile.written {
		how = "kept from an earlier run"
	}
	m.printf("values file of the plane chart: %s (%s)", rl.planeFile.path, how)
	m.printf("steps, in this order:")
	m.printSteps(m.relocationSteps(rl))
	m.printf("then install the plane chart yourself:")
	m.printf("  %s", shellJoin(m.planeInstall(helm, rl)))
}

// relocationSteps lists what prepareRelocation and carryVolumes change.
func (m *Migrator) relocationSteps(rl *relocation) []step {
	o, plane := rl.opts, rl.plane.Name
	steps := []step{{text: fmt.Sprintf("create namespace %s, and copy into it the Secrets, ConfigMaps and ExternalSecrets "+
		"of %s that no chart, controller or cert-manager manages", o.To, o.From)}}
	if o.Plane != planeControl {
		steps = append(steps, step{text: fmt.Sprintf("copy the CA of the cluster gateway from %s", rl.newCP)})
	}
	steps = append(steps, step{text: fmt.Sprintf("turn any NodePort Service of release %s into a ClusterIP one", plane)})
	switch {
	case o.Plane == planeObservability:
		steps = append(steps, step{text: fmt.Sprintf("scale every Deployment and StatefulSet of release %s to zero", plane)})
	case len(rl.claims) > 0:
		steps = append(steps, step{text: fmt.Sprintf("scale the Deployments and StatefulSets of release %s that mount a carried volume to zero", plane)})
	}
	steps = append(steps,
		step{text: fmt.Sprintf("add the openriti.dev keys of their openchoreo.dev labels to the infrastructure labels of the gateways in %s", o.From)},
		step{text: fmt.Sprintf("detach the routes of release %s from the gateways in %s, as the OpenRiti chart replaces them", plane, o.From)})
	for i := range rl.isolating {
		p := &rl.isolating[i]
		steps = append(steps, step{text: fmt.Sprintf("create network policy %s in %s, which admits the pods of %s to the pods network policy %s selects",
			allowPolicyName(p.Name), o.From, o.To, p.Name)})
	}
	for i := range rl.claims {
		c := &rl.claims[i]
		steps = append(steps, step{text: fmt.Sprintf("keep volume %s, and carry its claim %s to %s as %s",
			c.Spec.VolumeName, c.Name, o.To, carriedClaimName(c, rl.plane))})
	}
	return steps
}

// planeInstall is the command that installs the OpenRiti plane chart.
func (m *Migrator) planeInstall(helm helmCLI, rl *relocation) []string {
	return helm.command("install", rl.opts.Release, planeChartRepo+"/"+rl.opts.Release, "--namespace", rl.opts.To,
		"--values", rl.planeFile.path, "--wait", "--timeout", helm.timeout.String())
}

// writePlaneValues writes the values the plane release was installed with, renamed for the
// OpenRiti chart, unless the file exists. The chart writes the openchoreo.dev label keys as
// well, routes through the gateways that stay, and reaches the releases that stay.
func (m *Migrator) writePlaneValues(ctx context.Context, helm helmCLI, rl *relocation) error {
	user, err := helm.values(ctx, *rl.plane, false)
	if err != nil {
		return err
	}
	values, _ := newRenamer(rl.moves, true).value(user).(map[string]any)
	if values == nil {
		values = map[string]any{}
	}
	setPath(values, []string{"global", "legacyLabelKeys"}, true)
	if err := m.gatewayValues(ctx, values, rl.opts.Plane, rl.opts.From); err != nil {
		return err
	}
	if len(rl.stays) > 0 && rl.opts.Plane == planeObservability {
		if err := m.stayingValues(ctx, helm, rl, values); err != nil {
			return err
		}
	}
	path := rl.opts.valuesPath(rl.opts.Release)
	header := fmt.Sprintf("# Values of release %s (chart %s), renamed for the OpenRiti chart.\n", rl.plane.Name, rl.plane.Version)
	written, err := writeValues(path, header, values)
	if err != nil {
		return fmt.Errorf("values of the plane chart: %w", err)
	}
	rl.planeFile = &valuesFile{path: path, written: written}
	return nil
}

// adapterURLs maps the observer's settings for the adapters of the observability modules to the
// observer's default URL, which applies when an older chart has no such setting.
var adapterURLs = map[string]string{
	"logsAdapter":    "http://logs-adapter:9098",
	"tracingAdapter": "http://tracing-adapter:9100",
	"metricsAdapter": "http://metrics-adapter:9099",
	"finOpsAdapter":  "http://finops-adapter:9101",
}

// stayingValues points the observer at the adapters that stay in the old namespace, which it
// finds by bare service name by default, and admits the pods of the old namespace, which call
// the observer.
func (m *Migrator) stayingValues(ctx context.Context, helm helmCLI, rl *relocation, values map[string]any) error {
	all, err := helm.values(ctx, *rl.plane, true)
	if err != nil {
		return err
	}
	for key, fallback := range adapterURLs {
		raw, _ := lookupPath(all, "observer", key, "url").(string)
		if raw == "" {
			raw = fallback
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		labels := strings.Split(u.Hostname(), ".")
		if len(labels) > 1 && labels[1] != rl.opts.From {
			continue
		}
		svc := &corev1.Service{}
		err = m.cp.Get(ctx, client.ObjectKey{Namespace: rl.opts.From, Name: labels[0]}, svc)
		if apierrors.IsNotFound(err) || (err == nil && svc.Annotations[helmReleaseName] == rl.plane.Name) {
			continue
		}
		if err != nil {
			return fmt.Errorf("service %s/%s: %w", rl.opts.From, labels[0], err)
		}
		host := labels[0] + "." + rl.opts.From
		if port := u.Port(); port != "" {
			host += ":" + port
		}
		u.Host = host
		setPath(values, []string{"observer", key, "url"}, u.String())
	}
	ingress, _ := lookupPath(values, "networkPolicy", "additionalIngress").([]any)
	ingress = append(ingress, map[string]any{"from": []any{map[string]any{
		"namespaceSelector": map[string]any{"matchLabels": map[string]any{namespaceNameLabel: rl.opts.From}},
	}}})
	setPath(values, []string{"networkPolicy", "additionalIngress"}, ingress)
	return nil
}

// prepareRelocation creates the new namespace with its inputs, stops what must not run while
// volumes move, and keeps the volumes.
func (m *Migrator) prepareRelocation(ctx context.Context, rl *relocation) error {
	if err := m.ensureNamespace(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	if err := m.copyInputs(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	if rl.opts.Plane != planeControl {
		if err := m.copyGatewayCA(ctx, rl.newCP, rl.opts.To); err != nil {
			return err
		}
	}
	if err := m.releaseNodePorts(ctx, rl.opts.From, rl.plane.Name); err != nil {
		return err
	}
	if err := m.stopWorkloads(ctx, rl.opts.From, rl.plane.Name, rl.opts.Plane == planeObservability, rl.claims); err != nil {
		return err
	}
	if err := m.labelGateways(ctx, rl.opts.From); err != nil {
		return err
	}
	if err := m.detachReleaseRoutes(ctx, rl.opts.From, rl.plane.Name); err != nil {
		return err
	}
	if err := m.admitNewPlane(ctx, rl.opts.From, rl.opts.To, rl.isolating); err != nil {
		return err
	}
	for _, c := range rl.claims {
		if err := m.retainVolume(ctx, c.Spec.VolumeName); err != nil {
			return err
		}
	}
	return nil
}

// admitNewPlane lets the pods of the new namespace reach the releases that stay in the old one.
// Pods no network policy selects admit them already. For each policy that isolates pods, it adds
// one that selects the same pods and admits the new namespace, so nothing else changes.
func (m *Migrator) admitNewPlane(ctx context.Context, from, to string, isolating []networkingv1.NetworkPolicy) error {
	for i := range isolating {
		p := &isolating[i]
		policy := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   from,
				Name:        allowPolicyName(p.Name),
				Labels:      map[string]string{labelManagedBy: FieldManager},
				Annotations: map[string]string{annotationAdmitsFor: p.Name},
			},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: p.Spec.PodSelector,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: to}},
				}}}},
			},
		}
		m.printf("admitting the pods of %s to the pods network policy %s/%s selects, with network policy %s", to, from, p.Name, policy.Name)
		if err := m.cp.Create(ctx, policy, client.FieldOwner(FieldManager)); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("network policy %s/%s: %w", from, policy.Name, err)
		}
	}
	return nil
}

// isolatingPolicies lists the network policies of ns, other than the allow policies, that
// restrict ingress to the pods they select.
func (m *Migrator) isolatingPolicies(ctx context.Context, ns string) ([]networkingv1.NetworkPolicy, error) {
	list := &networkingv1.NetworkPolicyList{}
	if err := m.cp.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	var out []networkingv1.NetworkPolicy
	for i := range list.Items {
		p := &list.Items[i]
		if isAllowPolicy(p) {
			continue
		}
		// A policy without policyTypes always restricts ingress.
		if len(p.Spec.PolicyTypes) == 0 || slices.Contains(p.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
			out = append(out, *p)
		}
	}
	return out, nil
}

// allowPolicies lists the allow policies relocate added in ns.
func (m *Migrator) allowPolicies(ctx context.Context, ns string) ([]networkingv1.NetworkPolicy, error) {
	list := &networkingv1.NetworkPolicyList{}
	if err := m.cp.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelManagedBy: FieldManager}); err != nil {
		return nil, err
	}
	var out []networkingv1.NetworkPolicy
	for i := range list.Items {
		if isAllowPolicy(&list.Items[i]) {
			out = append(out, list.Items[i])
		}
	}
	return out, nil
}

func isAllowPolicy(p *networkingv1.NetworkPolicy) bool {
	return p.Labels[labelManagedBy] == FieldManager && strings.HasPrefix(p.Name, allowPolicyPrefix)
}

// allowPolicyName names the allow policy for the pods of the given policy.
func allowPolicyName(policy string) string {
	name := allowPolicyPrefix + "-" + policy
	if len(name) <= validation.DNS1123SubdomainMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(policy))
	suffix := hex.EncodeToString(sum[:])[:10]
	return strings.TrimRight(name[:validation.DNS1123SubdomainMaxLength-len(suffix)-1], ".-") + "-" + suffix
}

// carryVolumes carries the volumes of the plane release to the new namespace.
func (m *Migrator) carryVolumes(ctx context.Context, rl *relocation) error {
	for i := range rl.claims {
		if err := m.carryClaim(ctx, &rl.claims[i], rl.opts, rl.plane); err != nil {
			return err
		}
	}
	return m.bindPendingClaims(ctx, rl.opts.From, rl.opts.To)
}

// relocatedNamespaces maps each relocated namespace to the namespace that replaces it.
func (m *Migrator) relocatedNamespaces(ctx context.Context) (map[string]string, error) {
	list := &corev1.NamespaceList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, ns := range list.Items {
		if from := ns.Annotations[annotationRelocatedFrom]; from != "" {
			out[from] = ns.Name
		}
	}
	return out, nil
}

func (m *Migrator) ensureNamespace(ctx context.Context, from, to string) error {
	old := &corev1.Namespace{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: from}, old); err != nil {
		return fmt.Errorf("namespace %s: %w", from, err)
	}
	ns := &corev1.Namespace{}
	err := m.cp.Get(ctx, client.ObjectKey{Name: to}, ns)
	if apierrors.IsNotFound(err) {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: to, Labels: map[string]string{}}}
		for k, v := range old.Labels {
			if k != corev1.LabelMetadataName {
				ns.Labels[k] = v
			}
		}
		ns.Annotations = map[string]string{annotationRelocatedFrom: from}
		m.printf("creating namespace %s", to)
		return m.cp.Create(ctx, ns, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	if got := ns.Annotations[annotationRelocatedFrom]; got != "" && got != from {
		return fmt.Errorf("namespace %s replaces %s, not %s", to, got, from)
	}
	patch := client.MergeFrom(ns.DeepCopy())
	if ns.Annotations == nil {
		ns.Annotations = map[string]string{}
	}
	ns.Annotations[annotationRelocatedFrom] = from
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	for k, v := range old.Labels {
		if _, ok := ns.Labels[k]; !ok {
			ns.Labels[k] = v
		}
	}
	return m.cp.Patch(ctx, ns, patch, client.FieldOwner(FieldManager))
}

var inputKinds = []schema.GroupVersionKind{
	{Version: "v1", Kind: "Secret"},
	{Version: "v1", Kind: "ConfigMap"},
	{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"},
}

// isInput reports whether an object was created by hand rather than by a chart, a controller
// or cert-manager, and so must be copied to the new namespace.
func isInput(obj *unstructured.Unstructured) bool {
	if len(obj.GetOwnerReferences()) > 0 || obj.GetAnnotations()[helmReleaseName] != "" ||
		obj.GetAnnotations()["cert-manager.io/certificate-name"] != "" {
		return false
	}
	switch obj.GetName() {
	case "kube-root-ca.crt", gatewayCAName:
		return false
	}
	typ, _, _ := unstructured.NestedString(obj.Object, "type")
	return typ != string(corev1.SecretTypeServiceAccountToken) && typ != "helm.sh/release.v1"
}

func (m *Migrator) copyInputs(ctx context.Context, from, to string) error {
	for _, gvk := range inputKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list, client.InNamespace(from)); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s in %s: %w", gvk.Kind, from, err)
		}
		for i := range list.Items {
			old := &list.Items[i]
			if !isInput(old) {
				continue
			}
			obj := &unstructured.Unstructured{Object: map[string]any{}}
			for k, v := range old.Object {
				if k != "metadata" && k != "status" {
					obj.Object[k] = runtimeDeepCopy(v)
				}
			}
			obj.SetName(old.GetName())
			obj.SetNamespace(to)
			obj.SetLabels(old.GetLabels())
			annotations := old.GetAnnotations()
			delete(annotations, annotationLastApplied)
			obj.SetAnnotations(annotations)
			err := m.cp.Create(ctx, obj, client.FieldOwner(FieldManager))
			switch {
			case apierrors.IsAlreadyExists(err):
				m.printf("%s %s/%s exists", gvk.Kind, to, old.GetName())
			case err != nil:
				return fmt.Errorf("copy %s %s/%s: %w", gvk.Kind, from, old.GetName(), err)
			default:
				m.printf("copied %s %s to %s", gvk.Kind, old.GetName(), to)
			}
		}
	}
	return nil
}

// copyGatewayCA gives a plane's new agent the CA of the new control plane's cluster gateway.
func (m *Migrator) copyGatewayCA(ctx context.Context, controlPlane, to string) error {
	secret := &corev1.Secret{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: controlPlane, Name: gatewayCAName}, secret); err != nil {
		return fmt.Errorf("secret %s/%s, from the OpenRiti control plane chart: %w", controlPlane, gatewayCAName, err)
	}
	ca := string(secret.Data["ca.crt"])
	if ca == "" {
		return fmt.Errorf("secret %s/%s has no ca.crt", controlPlane, gatewayCAName)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: to, Name: gatewayCAName}}
	err := m.cp.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if apierrors.IsNotFound(err) {
		cm.Data = map[string]string{"ca.crt": ca}
		m.printf("creating ConfigMap %s/%s from the CA of %s", to, gatewayCAName, controlPlane)
		return m.cp.Create(ctx, cm, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	patch := client.MergeFrom(cm.DeepCopy())
	cm.Data = map[string]string{"ca.crt": ca}
	return m.cp.Patch(ctx, cm, patch, client.FieldOwner(FieldManager))
}

// stopWorkloads scales the Deployments, then StatefulSets, of a release in the old namespace to
// zero: all of them, or only those that mount a carried volume. Gateway proxies keep serving.
func (m *Migrator) stopWorkloads(ctx context.Context, ns, release string, all bool, claims []corev1.PersistentVolumeClaim) error {
	carried := map[string]bool{}
	for _, c := range claims {
		carried[c.Name] = true
	}
	mounts := func(spec corev1.PodSpec, templates []corev1.PersistentVolumeClaim) bool {
		if all || len(templates) > 0 {
			return true
		}
		for _, v := range spec.Volumes {
			if v.PersistentVolumeClaim != nil && carried[v.PersistentVolumeClaim.ClaimName] {
				return true
			}
		}
		return false
	}
	deployments := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, deployments, client.InNamespace(ns)); err != nil {
		return err
	}
	var stopped []client.Object
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if d.Annotations[helmReleaseName] != release || ownedByGateway(d) || !mounts(d.Spec.Template.Spec, nil) {
			continue
		}
		if err := m.scaleToZero(ctx, d, &d.Spec.Replicas); err != nil {
			return err
		}
		stopped = append(stopped, d)
	}
	if err := m.waitStopped(ctx, stopped); err != nil {
		return err
	}
	sets := &appsv1.StatefulSetList{}
	if err := m.cp.List(ctx, sets, client.InNamespace(ns)); err != nil {
		return err
	}
	stopped = nil
	for i := range sets.Items {
		s := &sets.Items[i]
		if s.Annotations[helmReleaseName] != release || !mounts(s.Spec.Template.Spec, s.Spec.VolumeClaimTemplates) {
			continue
		}
		if err := m.scaleToZero(ctx, s, &s.Spec.Replicas); err != nil {
			return err
		}
		stopped = append(stopped, s)
	}
	return m.waitStopped(ctx, stopped)
}

// releaseNodePorts turns the NodePort Services of a release in the old namespace into ClusterIP
// ones, so that the new plane chart can claim the same node ports. The type they had is recorded.
func (m *Migrator) releaseNodePorts(ctx context.Context, ns, release string) error {
	services := &corev1.ServiceList{}
	if err := m.cp.List(ctx, services, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range services.Items {
		svc := &services.Items[i]
		if svc.Annotations[helmReleaseName] != release || svc.Spec.Type != corev1.ServiceTypeNodePort {
			continue
		}
		m.printf("releasing the node ports of service %s/%s", svc.Namespace, svc.Name)
		patch := client.MergeFrom(svc.DeepCopy())
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		recorded, err := json.Marshal(releasedService{
			Type: svc.Spec.Type, ExternalTrafficPolicy: svc.Spec.ExternalTrafficPolicy, Ports: svc.Spec.Ports,
		})
		if err != nil {
			return err
		}
		svc.Annotations[annotationService] = string(recorded)
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.ExternalTrafficPolicy = ""
		for j := range svc.Spec.Ports {
			svc.Spec.Ports[j].NodePort = 0
		}
		if err := m.cp.Patch(ctx, svc, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
	}
	return nil
}

// releasedService is what releaseNodePorts changed on a Service.
type releasedService struct {
	Type                  corev1.ServiceType                  `json:"type"`
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy `json:"externalTrafficPolicy,omitempty"`
	Ports                 []corev1.ServicePort                `json:"ports"`
}

func workloadKind(obj client.Object) string {
	if _, ok := obj.(*appsv1.StatefulSet); ok {
		return "statefulset"
	}
	return "deployment"
}

func ownedByGateway(obj client.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == gatewayKind {
			return true
		}
	}
	return false
}

// scaleToZero records a workload's replicas and scales it to zero.
func (m *Migrator) scaleToZero(ctx context.Context, obj client.Object, replicas **int32) error {
	n := ptr.Deref(*replicas, 1)
	if n == 0 {
		return nil
	}
	m.printf("scaling %s %s/%s from %d to 0", workloadKind(obj), obj.GetNamespace(), obj.GetName(), n)
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[annotationReplicas] = strconv.Itoa(int(n))
	obj.SetAnnotations(annotations)
	*replicas = ptr.To[int32](0)
	return m.cp.Patch(ctx, obj, patch, client.FieldOwner(FieldManager))
}

// scaleBack restores the replicas scaleToZero recorded.
func (m *Migrator) scaleBack(ctx context.Context, obj client.Object, replicas **int32) error {
	recorded, ok := obj.GetAnnotations()[annotationReplicas]
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(recorded, 10, 32)
	if err != nil {
		return fmt.Errorf("%s/%s: annotation %s: %w", obj.GetNamespace(), obj.GetName(), annotationReplicas, err)
	}
	m.printf("scaling %s %s/%s back to %d", workloadKind(obj), obj.GetNamespace(), obj.GetName(), n)
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	annotations := obj.GetAnnotations()
	delete(annotations, annotationReplicas)
	obj.SetAnnotations(annotations)
	*replicas = ptr.To(int32(n))
	return m.cp.Patch(ctx, obj, patch, client.FieldOwner(FieldManager))
}

func (m *Migrator) waitStopped(ctx context.Context, workloads []client.Object) error {
	for _, obj := range workloads {
		var selector *metav1.LabelSelector
		switch w := obj.(type) {
		case *appsv1.Deployment:
			selector = w.Spec.Selector
		case *appsv1.StatefulSet:
			selector = w.Spec.Selector
		}
		sel, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return err
		}
		what := fmt.Sprintf("the pods of %s/%s to stop", obj.GetNamespace(), obj.GetName())
		if err := m.wait(ctx, what, func(ctx context.Context) (bool, error) {
			pods := &corev1.PodList{}
			if err := m.cp.List(ctx, pods, client.InNamespace(obj.GetNamespace()), client.MatchingLabelsSelector{Selector: sel}); err != nil {
				return false, err
			}
			return len(pods.Items) == 0, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// retainVolume keeps a volume when its claim is deleted.
func (m *Migrator) retainVolume(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: name}, pv); err != nil {
		return fmt.Errorf("volume %s: %w", name, err)
	}
	if pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimRetain {
		return nil
	}
	patch := client.MergeFrom(pv.DeepCopy())
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[annotationReclaimPolicy] = string(pv.Spec.PersistentVolumeReclaimPolicy)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
	m.printf("retaining volume %s", name)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// carriedClaimName is the name a claim gets in the new namespace: the plane chart renamed its
// openchoreo- objects.
func carriedClaimName(c *corev1.PersistentVolumeClaim, plane *helmRelease) string {
	if plane != nil && c.Annotations[helmReleaseName] == plane.Name {
		if rest, ok := strings.CutPrefix(c.Name, "openchoreo-"); ok {
			return "openriti-" + rest
		}
	}
	return c.Name
}

// carryClaim moves a claim to the new namespace with its volume: the new claim is created for
// the volume, the old one deleted, and the volume bound to the new one. A claim of the plane
// chart is made adoptable by the new plane release.
func (m *Migrator) carryClaim(ctx context.Context, old *corev1.PersistentVolumeClaim, opts RelocateOptions, plane *helmRelease) error {
	pvName := old.Spec.VolumeName
	if pvName == "" {
		m.printf("volume claim %s/%s is not bound, skipped", old.Namespace, old.Name)
		return nil
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: opts.To, Name: carriedClaimName(old, plane), Labels: map[string]string{}, Annotations: map[string]string{},
	}}
	for k, v := range old.Labels {
		claim.Labels[k] = v
	}
	if release := old.Annotations[helmReleaseName]; release != "" {
		if plane != nil && release == plane.Name {
			release = opts.Release
		}
		claim.Labels[labelManagedBy] = "Helm"
		claim.Annotations[helmReleaseName] = release
		claim.Annotations[helmReleaseNamespace] = opts.To
	}
	pv := &corev1.PersistentVolume{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		return fmt.Errorf("volume %s: %w", pvName, err)
	}
	if err := m.recordOriginalClaim(ctx, pv, old); err != nil {
		return err
	}
	claim.Spec = corev1.PersistentVolumeClaimSpec{
		AccessModes:      old.Spec.AccessModes,
		StorageClassName: old.Spec.StorageClassName,
		VolumeMode:       old.Spec.VolumeMode,
		VolumeName:       pvName,
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: pv.Spec.Capacity[corev1.ResourceStorage]},
		},
	}
	m.printf("carrying volume %s from claim %s/%s to %s/%s", pvName, old.Namespace, old.Name, claim.Namespace, claim.Name)
	if err := m.cp.Create(ctx, claim, client.FieldOwner(FieldManager)); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create claim %s/%s: %w", claim.Namespace, claim.Name, err)
		}
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return err
		}
	}
	if err := client.IgnoreNotFound(m.cp.Delete(ctx, old)); err != nil {
		return fmt.Errorf("delete claim %s/%s: %w", old.Namespace, old.Name, err)
	}
	if err := m.wait(ctx, "claim "+old.Namespace+"/"+old.Name+" to be deleted", func(ctx context.Context) (bool, error) {
		err := m.cp.Get(ctx, client.ObjectKeyFromObject(old), &corev1.PersistentVolumeClaim{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}); err != nil {
		return err
	}
	return m.bindVolume(ctx, pvName, claim)
}

// recordOriginalClaim keeps, on a volume, the claim it is carried from, for rollback. A volume
// carried before keeps its first record.
func (m *Migrator) recordOriginalClaim(ctx context.Context, pv *corev1.PersistentVolume, old *corev1.PersistentVolumeClaim) error {
	if _, ok := pv.Annotations[annotationOriginalClaim]; ok {
		return nil
	}
	original := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: old.Namespace, Name: old.Name, Labels: old.Labels, Annotations: map[string]string{},
	}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: old.Spec.AccessModes, StorageClassName: old.Spec.StorageClassName,
		VolumeMode: old.Spec.VolumeMode, Resources: old.Spec.Resources,
	}}
	for k, v := range old.Annotations {
		if k != annotationLastApplied && !strings.HasPrefix(k, "pv.kubernetes.io/") {
			original.Annotations[k] = v
		}
	}
	data, err := json.Marshal(original)
	if err != nil {
		return err
	}
	patch := client.MergeFrom(pv.DeepCopy())
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[annotationOriginalClaim] = string(data)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// bindPendingClaims binds the claims an earlier run created but did not bind, once their
// old claims are gone.
func (m *Migrator) bindPendingClaims(ctx context.Context, from, to string) error {
	claims := &corev1.PersistentVolumeClaimList{}
	if err := m.cp.List(ctx, claims, client.InNamespace(to)); err != nil {
		return err
	}
	for i := range claims.Items {
		c := &claims.Items[i]
		if c.Status.Phase != corev1.ClaimPending || c.Spec.VolumeName == "" {
			continue
		}
		pv := &corev1.PersistentVolume{}
		if err := m.cp.Get(ctx, client.ObjectKey{Name: c.Spec.VolumeName}, pv); err != nil {
			return fmt.Errorf("volume %s: %w", c.Spec.VolumeName, err)
		}
		if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace == from {
			err := m.cp.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &corev1.PersistentVolumeClaim{})
			if err == nil {
				return fmt.Errorf("claim %s/%s still holds volume %s", ref.Namespace, ref.Name, pv.Name)
			}
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		if err := m.bindVolume(ctx, pv.Name, c); err != nil {
			return err
		}
	}
	return nil
}

// bindVolume binds a released volume to a claim, then restores its reclaim policy.
func (m *Migrator) bindVolume(ctx context.Context, pvName string, claim *corev1.PersistentVolumeClaim) error {
	ref, err := json.Marshal(map[string]any{"spec": map[string]any{"claimRef": map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"namespace": claim.Namespace, "name": claim.Name, "uid": claim.UID, "resourceVersion": nil,
	}}})
	if err != nil {
		return err
	}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}
	if err := m.cp.Patch(ctx, pv, client.RawPatch(types.MergePatchType, ref), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("bind volume %s: %w", pvName, err)
	}
	if err := m.wait(ctx, "claim "+claim.Namespace+"/"+claim.Name+" to bind", func(ctx context.Context) (bool, error) {
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return false, err
		}
		return claim.Status.Phase == corev1.ClaimBound, nil
	}); err != nil {
		return err
	}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		return err
	}
	policy, ok := pv.Annotations[annotationReclaimPolicy]
	if !ok {
		return nil
	}
	patch := client.MergeFrom(pv.DeepCopy())
	delete(pv.Annotations, annotationReclaimPolicy)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimPolicy(policy)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// gatewayValues makes the OpenRiti plane chart route through the gateway the old plane release
// created, which stays in the old namespace, instead of creating one of its own.
func (m *Migrator) gatewayValues(ctx context.Context, values map[string]any, plane, from string) error {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	err := m.cp.Get(ctx, client.ObjectKey{Namespace: from, Name: gatewayName}, gw)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		m.printf("%s holds no %s gateway: the chart creates its own, and routes through it", from, gatewayName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("gateway %s/%s: %w", from, gatewayName, err)
	}
	setPath(values, []string{"gateway", "enabled"}, false)
	if plane != planeData {
		// The data plane chart has no routes of its own; the data planes and environments
		// name the gateway their workloads route through.
		setPath(values, []string{"gateway", "parentRef"}, map[string]any{"name": gatewayName, "namespace": from})
	}
	return nil
}

// reportReferences lists the workloads and bindings whose specs name the old namespace, such
// as the address of a collector in it. They keep working until the old namespace is deleted.
func (m *Migrator) reportReferences(ctx context.Context, ns string) error {
	re := regexp.MustCompile(`(^|[^a-z0-9-])` + regexp.QuoteMeta(ns) + `($|[^a-z0-9-])`)
	lists := []client.ObjectList{&openchoreov1alpha1.WorkloadList{}, &openchoreov1alpha1.ReleaseBindingList{}}
	var found []string
	for _, list := range lists {
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return err
		}
		items, err := apimeta.ExtractList(list)
		if err != nil {
			return err
		}
		for _, item := range items {
			obj := item.(client.Object)
			data, err := json.Marshal(item)
			if err != nil {
				return err
			}
			if re.Match(data) {
				found = append(found, fmt.Sprintf("%T %s/%s", obj, obj.GetNamespace(), obj.GetName()))
			}
		}
	}
	if len(found) > 0 {
		m.printf("these name the namespace %s; repoint them before it is deleted:", ns)
		for _, f := range found {
			m.printf("  %s", strings.TrimPrefix(f, "*v1alpha1."))
		}
	}
	return nil
}
