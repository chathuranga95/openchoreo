// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
)

const agentNamespace = "openriti-data-plane"

// registerObjects is a data plane whose agent connected before, at an earlier time, and
// whose new agent's CA waits in agentNamespace.
func registerObjects(releases ...*openchoreov1alpha1.RenderedRelease) []client.Object {
	development := &openchoreov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "development", Namespace: "default"}}
	development.Spec.DataPlaneRef = &openchoreov1alpha1.DataPlaneRef{Kind: "ClusterDataPlane", Name: "default"}
	staging := &openchoreov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "staging", Namespace: "default"}}
	staging.Spec.DataPlaneRef = &openchoreov1alpha1.DataPlaneRef{Kind: "ClusterDataPlane", Name: "other"}
	earlier := metav1.NewTime(metav1.Now().Add(-time.Hour))
	cdp := &openchoreov1alpha1.ClusterDataPlane{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cdp.Status.AgentConnection = &openchoreov1alpha1.AgentConnectionStatus{Connected: true, LastConnectedTime: &earlier}
	objs := []client.Object{
		development, staging, cdp,
		&openchoreov1alpha1.ClusterDataPlane{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: agentNamespace}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: agentNamespace, Name: "cluster-agent-tls"},
			Data:       map[string][]byte{"ca.crt": []byte("new-ca")},
		},
	}
	for _, rr := range releases {
		objs = append(objs, rr)
	}
	return objs
}

func appliedRelease(name, env string, applied bool) *openchoreov1alpha1.RenderedRelease {
	rr := release(name)
	rr.Spec.EnvironmentName = env
	status := metav1.ConditionFalse
	if applied {
		status = metav1.ConditionTrue
	}
	rr.Status.Conditions = []metav1.Condition{{
		Type: renderedrelease.ConditionResourcesApplied, Status: status, Reason: "Test", LastTransitionTime: metav1.Now(),
	}}
	return rr
}

// agentConnects marks the plane's agent connected again once its CA is written, as the
// plane controller does when the new agent connects.
var agentConnects = interceptor.Funcs{
	Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if err := c.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		if u, ok := obj.(*unstructured.Unstructured); !ok || u.GetKind() != "ClusterDataPlane" {
			return nil
		}
		dp := &openchoreov1alpha1.ClusterDataPlane{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), dp); err != nil {
			return err
		}
		now := metav1.Now()
		dp.Status.AgentConnection = &openchoreov1alpha1.AgentConnectionStatus{Connected: true, LastConnectedTime: &now}
		return c.Status().Update(ctx, dp)
	},
}

func retried(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	rr := &openchoreov1alpha1.RenderedRelease{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, rr))
	_, ok := rr.Annotations[annotationRetry]
	return ok
}

func TestRegisterRetriesReleases(t *testing.T) {
	held := appliedRelease("held", "development", false)
	held.Annotations = map[string]string{renderedrelease.HoldAnnotation: holderPromote}
	c := fake.NewClientBuilder().WithScheme(Scheme()).
		WithStatusSubresource(&openchoreov1alpha1.ClusterDataPlane{}).
		WithObjects(registerObjects(
			appliedRelease("failed", "development", false),
			appliedRelease("applied", "development", true),
			held,
			appliedRelease("elsewhere", "staging", false),
		)...).
		WithInterceptorFuncs(agentConnects).Build()
	m := testMigrator(c)

	require.NoError(t, m.Register(context.Background(), "ClusterDataPlane/default", agentNamespace))

	assert.True(t, retried(t, c, "failed"), "a release of the plane that failed to apply is retried")
	assert.False(t, retried(t, c, "applied"), "an applied one is left")
	assert.False(t, retried(t, c, "held"), "a held one is left")
	assert.False(t, retried(t, c, "elsewhere"), "a release of another plane is left")
}

func TestRegisterWaitsForTheNewAgent(t *testing.T) {
	ctx := context.Background()
	// The plane still reports the earlier agent's connection, so the new agent never connects.
	c := fake.NewClientBuilder().WithScheme(Scheme()).
		WithStatusSubresource(&openchoreov1alpha1.ClusterDataPlane{}).
		WithObjects(registerObjects(appliedRelease("failed", "development", false))...).Build()
	m := testMigrator(c)

	err := m.Register(ctx, "ClusterDataPlane/default", agentNamespace)
	require.ErrorContains(t, err, "timed out waiting for the agent in "+agentNamespace+" to connect")
	assert.False(t, retried(t, c, "failed"), "a retry before the agent connects would fail again")
	dp := &openchoreov1alpha1.ClusterDataPlane{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "default"}, dp))
	assert.Equal(t, "new-ca", dp.Spec.ClusterAgent.ClientCA.Value, "the agent is trusted all the same")

	c = fake.NewClientBuilder().WithScheme(Scheme()).
		WithStatusSubresource(&openchoreov1alpha1.ClusterDataPlane{}).
		WithObjects(registerObjects(appliedRelease("applied", "development", true))...).Build()
	require.NoError(t, testMigrator(c).Register(ctx, "ClusterDataPlane/default", agentNamespace),
		"with nothing to retry, register does not wait")
}
