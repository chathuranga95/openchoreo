// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testFrom    = "openchoreo-observability-plane"
	testTo      = "openriti-observability-plane"
	testRelease = "openchoreo-observability-plane"
	testModule  = "observability-logs-opensearch"
)

func ofRelease(release string) map[string]string {
	return map[string]string{helmReleaseName: release}
}

func TestReleaseClaims(t *testing.T) {
	claim := func(name string, annotations map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: testFrom, Name: name, Annotations: annotations}}
	}
	set := func(name, release, template string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: testFrom, Name: name, Annotations: ofRelease(release)},
			Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{ObjectMeta: metav1.ObjectMeta{Name: template}},
			}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		claim("observer-alerts-data", ofRelease(testRelease)),
		claim("data-rca-0", nil),
		claim("data-rca-backup", nil),
		claim("opensearch-master-opensearch-master-0", nil),
		set("rca", testRelease, "data"),
		set("opensearch-master", testModule, "opensearch-master"),
	).Build()
	m := testMigrator(c)

	claims, err := m.releaseClaims(context.Background(), testFrom, testRelease)
	require.NoError(t, err)
	var names []string
	for _, c := range claims {
		names = append(names, c.Name)
	}
	assert.ElementsMatch(t, []string{"observer-alerts-data", "data-rca-0"}, names,
		"the release's claims and its StatefulSets' claims, not the module's")
}

func TestOnlyThePlaneReleaseStops(t *testing.T) {
	ctx := context.Background()
	deployment := func(name, release string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: testFrom, Name: name, Annotations: ofRelease(release)},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}},
		}
	}
	nodePort := func(name, release string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: testFrom, Name: name, Annotations: ofRelease(release)},
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, Ports: []corev1.ServicePort{{Port: 80, NodePort: 30080}}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		deployment("observer", testRelease), deployment("logs-adapter", testModule),
		nodePort("observer", testRelease), nodePort("opensearch", testModule),
	).Build()
	m := testMigrator(c)

	require.NoError(t, m.stopWorkloads(ctx, testFrom, testRelease, true, nil))
	require.NoError(t, m.releaseNodePorts(ctx, testFrom, testRelease))

	replicas := func(name string) int32 {
		d := &appsv1.Deployment{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testFrom, Name: name}, d))
		return ptr.Deref(d.Spec.Replicas, 1)
	}
	assert.Equal(t, int32(0), replicas("observer"))
	assert.Equal(t, int32(1), replicas("logs-adapter"), "a module keeps running")
	serviceType := func(name string) corev1.ServiceType {
		svc := &corev1.Service{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testFrom, Name: name}, svc))
		return svc.Spec.Type
	}
	assert.Equal(t, corev1.ServiceTypeClusterIP, serviceType("observer"))
	assert.Equal(t, corev1.ServiceTypeNodePort, serviceType("opensearch"), "a module keeps its node ports")
}

// valuesHelm is a helm whose releases were all installed with the given values.
func valuesHelm(t *testing.T, values string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helm")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho '"+values+"'\n"), 0o700)) //nolint:gosec // the fake helm runs as a program
	return path
}

func TestStayingValues(t *testing.T) {
	service := func(name, release string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: testFrom, Name: name, Annotations: ofRelease(release)}}
	}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		service("logs-adapter", testModule), service("tracing-adapter", testRelease),
		service("metrics-adapter", "observability-metrics-prometheus"),
	).Build()
	m := testMigrator(c)
	m.opts.Helm = valuesHelm(t, `{"observer":{`+
		`"logsAdapter":{"url":"http://logs-adapter:9098"},`+
		`"tracingAdapter":{"url":"http://tracing-adapter:9100"},`+
		`"finOpsAdapter":{"url":"http://finops-adapter.elsewhere:9101"}}}`)
	rl := &relocation{opts: RelocateOptions{Plane: planeObservability, From: testFrom, To: testTo},
		plane: &helmRelease{Name: testRelease, Namespace: testFrom}}
	values := map[string]any{"networkPolicy": map[string]any{"additionalIngress": []any{"operator rule"}}}

	require.NoError(t, m.stayingValues(context.Background(), m.helm(), rl, values))

	assert.Equal(t, map[string]any{
		"observer": map[string]any{
			"logsAdapter":    map[string]any{"url": "http://logs-adapter." + testFrom + ":9098"},
			"metricsAdapter": map[string]any{"url": "http://metrics-adapter." + testFrom + ":9099"},
		},
		"networkPolicy": map[string]any{"additionalIngress": []any{
			"operator rule",
			map[string]any{"from": []any{map[string]any{
				"namespaceSelector": map[string]any{"matchLabels": map[string]any{namespaceNameLabel: testFrom}},
			}}},
		}},
	}, values, "only the adapter of a module that stays is pointed at the old namespace; the plane's own and another namespace's are left")
}

func TestAdmitNewPlane(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(Scheme()).Build()
	m := testMigrator(c)

	require.NoError(t, m.admitNewPlane(ctx, testFrom, testTo))
	require.NoError(t, m.admitNewPlane(ctx, testFrom, testTo), "a second run keeps the policy")

	policy := &networkingv1.NetworkPolicy{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testFrom, Name: allowPolicyName}, policy))
	assert.Empty(t, policy.Spec.PodSelector.MatchLabels, "it selects every pod")
	require.Len(t, policy.Spec.Ingress, 1)
	assert.Equal(t, map[string]string{namespaceNameLabel: testTo}, policy.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels)
}

func TestRelocationSteps(t *testing.T) {
	m := testMigrator(nil)
	rl := &relocation{
		opts:   RelocateOptions{Plane: planeObservability, From: "old", To: "new"},
		newCP:  "cp",
		plane:  &helmRelease{Name: "plane"},
		stays:  []helmRelease{{Name: "logs"}},
		claims: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-1"}}},
	}
	var lines []string
	for _, s := range m.relocationSteps(rl) {
		lines = append(lines, s.text)
	}
	assert.Equal(t, []string{
		"create namespace new, and copy into it the Secrets, ConfigMaps and ExternalSecrets of old that no chart, controller or cert-manager manages",
		"copy the CA of the cluster gateway from cp",
		"turn any NodePort Service of release plane into a ClusterIP one",
		"scale every Deployment and StatefulSet of release plane to zero",
		"add the openriti.dev keys of their openchoreo.dev labels to the infrastructure labels of the gateways in old",
		"detach the routes of release plane from the gateways in old, as the OpenRiti chart replaces them",
		"create network policy " + allowPolicyName + " in old, which admits the pods of new",
		"keep volume pv-1, and carry its claim data to new as data",
	}, lines)
}

func TestCleanupLeavesOtherReleases(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	addHelmRelease(t, dir, testFrom, testRelease, "openchoreo-observability-plane", "1.3.0")
	addHelmRelease(t, dir, testFrom, testModule, testModule, "0.8.2")
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTo, Annotations: map[string]string{annotationRelocatedFrom: testFrom}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testFrom}},
	).Build()
	out := &bytes.Buffer{}
	m := testMigrator(c)
	m.opts.Out, m.opts.Helm, m.opts.Timeout = out, fakeHelm(t, dir), time.Minute

	plan, err := m.planCleanupRelocated(ctx)
	require.NoError(t, err)
	m.printCleanupSteps(plan)
	require.NoError(t, m.cleanupRelocated(ctx, plan))

	_, err = os.Stat(filepath.Join(dir, "releases", testFrom, testRelease))
	assert.True(t, os.IsNotExist(err), "the old plane release is uninstalled")
	_, err = os.Stat(filepath.Join(dir, "releases", testFrom, testModule))
	require.NoError(t, err, "the module stays")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: testFrom}, &corev1.Namespace{}), "and so does its namespace")
	assert.Contains(t, out.String(), testFrom+" stays: the releases "+testModule+" stay in it")
	assert.NotContains(t, out.String(), "delete namespace")
	assert.False(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: testFrom}, &corev1.Namespace{})))
}
