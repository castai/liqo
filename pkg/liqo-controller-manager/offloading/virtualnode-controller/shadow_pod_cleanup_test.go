// Copyright 2019-2026 The Liqo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package virtualnodectrl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	liqov1beta1 "github.com/liqotech/liqo/apis/core/v1beta1"
	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	vkpodforge "github.com/liqotech/liqo/pkg/virtualKubelet/forge"
	vkforge "github.com/liqotech/liqo/pkg/vkMachinery/forge"
)

const (
	cleanupHomeClusterID liqov1beta1.ClusterID = "main-cluster"
	cleanupRemoteID      liqov1beta1.ClusterID = "edge-cluster"
	cleanupTenantNS                            = "liqo-tenant"
)

func cleanupTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(offloadingv1beta1.AddToScheme(scheme))
	utilruntime.Must(liqov1beta1.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	return scheme
}

func cleanupTestVirtualNode(name string) *offloadingv1beta1.VirtualNode {
	return &offloadingv1beta1.VirtualNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cleanupTenantNS},
		Spec:       offloadingv1beta1.VirtualNodeSpec{ClusterID: cleanupRemoteID},
	}
}

func testShadowPod(name, namespace, nodeName string, createdAt time.Time) *offloadingv1beta1.ShadowPod {
	return &offloadingv1beta1.ShadowPod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.NewTime(createdAt),
			Labels: map[string]string{
				vkpodforge.LiqoOriginClusterIDKey:      string(cleanupHomeClusterID),
				vkpodforge.LiqoDestinationClusterIDKey: string(cleanupRemoteID),
				vkpodforge.LiqoOriginClusterNodeName:   nodeName,
			},
		},
		Status: offloadingv1beta1.ShadowPodStatus{Phase: corev1.PodPending},
	}
}

func testRemoteClient(scheme *runtime.Scheme, objects ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestCleanupOrphanedShadowPods(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := require.New(t)
	scheme := cleanupTestScheme(t)
	now := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)

	orphanRunning := testShadowPod("orphan-running", "monitoring", "deleted-node", old)
	orphanRunning.Status.Phase = corev1.PodRunning
	edgeClient := testRemoteClient(scheme,
		testShadowPod("orphan-pending", "castai-agent", "deleted-node", old),
		orphanRunning,
		testShadowPod("young-orphan", "castai-agent", "deleted-node", now),
		testShadowPod("live-pod", "castai-agent", "live-node", old),
		testShadowPod("local-pod-present", "translated-namespace", "deleted-node", old),
		testShadowPod("unknown-origin", "castai-agent", "", old),
	)
	localPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "local-pod-present", Namespace: "original-namespace",
			Labels: map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
		},
		Spec: corev1.PodSpec{NodeName: "deleted-node"},
	}
	mainClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		cleanupTestVirtualNode("live-node"), localPod,
	).Build()
	vnr := &VirtualNodeReconciler{
		Client:        mainClient,
		HomeClusterID: cleanupHomeClusterID,
		timeNow:       func() time.Time { return now },
		remoteClientFactory: func(context.Context, *offloadingv1beta1.VirtualNode) (client.Client, error) {
			return edgeClient, nil
		},
	}

	r.NoError(vnr.cleanupOrphanedShadowPods(ctx, cleanupTestVirtualNode("live-node")))
	requireShadowPod(t, ctx, edgeClient, "orphan-pending", "castai-agent", false)
	requireShadowPod(t, ctx, edgeClient, "orphan-running", "monitoring", false)
	requireShadowPod(t, ctx, edgeClient, "young-orphan", "castai-agent", true)
	requireShadowPod(t, ctx, edgeClient, "live-pod", "castai-agent", true)
	requireShadowPod(t, ctx, edgeClient, "local-pod-present", "translated-namespace", true)
	requireShadowPod(t, ctx, edgeClient, "unknown-origin", "castai-agent", true)

	// Idempotency: once deleted, a second periodic pass leaves everything else untouched.
	r.NoError(vnr.cleanupOrphanedShadowPods(ctx, cleanupTestVirtualNode("live-node")))
	requireShadowPod(t, ctx, edgeClient, "live-pod", "castai-agent", true)
}

func TestCleanupOrphansIncidentScale(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := require.New(t)
	scheme := cleanupTestScheme(t)
	now := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)

	var mainObjects []client.Object
	for i := range 30 {
		mainObjects = append(mainObjects, cleanupTestVirtualNode(fmt.Sprintf("live-node-%d", i)))
	}
	mainClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mainObjects...).Build()
	var remoteObjects []client.Object
	for i := range 484 {
		remoteObjects = append(remoteObjects,
			testShadowPod(fmt.Sprintf("kvisor-%d", i), "castai-agent", fmt.Sprintf("deleted-%d", i), old),
			testShadowPod(fmt.Sprintf("alloy-%d", i), "monitoring", fmt.Sprintf("deleted-%d", i), old),
		)
	}
	for i := range 3 {
		remoteObjects = append(remoteObjects, testShadowPod(
			fmt.Sprintf("orphan-%d", i), "castai-agent", fmt.Sprintf("single-%d", i), old,
		))
	}
	for i := range 30 {
		remoteObjects = append(remoteObjects, testShadowPod(
			fmt.Sprintf("live-%d", i), "castai-agent", fmt.Sprintf("live-node-%d", i), old,
		))
	}
	for i := range 2 {
		remoteObjects = append(remoteObjects, testShadowPod(
			fmt.Sprintf("in-flight-%d", i), "castai-agent", fmt.Sprintf("new-%d", i), now,
		))
	}
	remoteObjects[0] = testShadowPod("kvisor-0", "castai-agent", "deleted-0", old)
	remoteObjects[0].(*offloadingv1beta1.ShadowPod).Status.Phase = corev1.PodRunning
	edgeClient := testRemoteClient(scheme, remoteObjects...)
	vnr := &VirtualNodeReconciler{
		Client:        mainClient,
		HomeClusterID: cleanupHomeClusterID,
		timeNow:       func() time.Time { return now },
		remoteClientFactory: func(context.Context, *offloadingv1beta1.VirtualNode) (client.Client, error) {
			return edgeClient, nil
		},
	}

	r.NoError(vnr.cleanupOrphanedShadowPods(ctx, cleanupTestVirtualNode("live-node-0")))
	var remaining offloadingv1beta1.ShadowPodList
	r.NoError(edgeClient.List(ctx, &remaining))
	r.Len(remaining.Items, 32)
}

func TestDeleteShadowPodsForVirtualNode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := require.New(t)
	scheme := cleanupTestScheme(t)
	old := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	edgeClient := testRemoteClient(scheme,
		testShadowPod("kvisor", "castai-agent", "deleted-node", old),
		testShadowPod("alloy", "monitoring", "deleted-node", old),
		testShadowPod("other-node", "castai-agent", "live-node", old),
	)
	vnr := &VirtualNodeReconciler{
		Client:        fake.NewClientBuilder().WithScheme(scheme).Build(),
		HomeClusterID: cleanupHomeClusterID,
		remoteClientFactory: func(context.Context, *offloadingv1beta1.VirtualNode) (client.Client, error) {
			return edgeClient, nil
		},
	}

	r.NoError(vnr.deleteShadowPodsForVirtualNode(ctx, cleanupTestVirtualNode("deleted-node")))
	requireShadowPod(t, ctx, edgeClient, "kvisor", "castai-agent", false)
	requireShadowPod(t, ctx, edgeClient, "alloy", "monitoring", false)
	requireShadowPod(t, ctx, edgeClient, "other-node", "castai-agent", true)
}

type failingShadowPodDeleteClient struct {
	client.Client
	name string
}

func (c failingShadowPodDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if obj.GetName() == c.name {
		return errors.New("injected remote delete failure")
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestRemoteShadowPodDeletionContinuesAndRetriesFailures(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := require.New(t)
	scheme := cleanupTestScheme(t)
	remoteClient := failingShadowPodDeleteClient{
		Client: testRemoteClient(scheme,
			testShadowPod("failing", "castai-agent", "deleted-node", time.Now()),
			testShadowPod("succeeding", "castai-agent", "deleted-node", time.Now()),
		),
		name: "failing",
	}
	count, err := deleteRemoteShadowPods(ctx, remoteClient, cleanupHomeClusterID, cleanupRemoteID,
		func(*offloadingv1beta1.ShadowPod) (bool, error) { return true, nil })
	r.ErrorContains(err, "injected remote delete failure")
	r.Equal(1, count)
	requireShadowPod(t, ctx, remoteClient, "failing", "castai-agent", true)
	requireShadowPod(t, ctx, remoteClient, "succeeding", "castai-agent", false)
}

func requireShadowPod(t *testing.T, ctx context.Context, cl client.Client, name, namespace string, expected bool) {
	t.Helper()
	err := cl.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &offloadingv1beta1.ShadowPod{})
	if expected {
		require.NoError(t, err)
		return
	}
	require.ErrorContains(t, err, "not found")
}

// orderedDeletionClient records physical deletion order; TypeMeta cannot be relied
// on here because fake-client list results strip it.
type orderedDeletionClient struct {
	client.Client
	calls *[]string
}

func (c orderedDeletionClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	var label string
	switch obj.(type) {
	case *corev1.Pod:
		label = "Pod"
	case *corev1.Node:
		label = "Node"
	case *offloadingv1beta1.ShadowPod:
		label = "ShadowPod"
	case *appsv1.Deployment:
		label = "Deployment"
	}
	if label != "" {
		*c.calls = append(*c.calls, label)
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestDeletionRoutineCleansRemoteShadowPodsBeforeVKDeletion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := require.New(t)
	scheme := cleanupTestScheme(t)
	vn := cleanupTestVirtualNode("cast-1")
	vn.DeletionTimestamp = ptrNow()

	// The local Node is still present in this case; this verifies cordon, DaemonSet
	// local cleanup, remote cleanup, and VK deletion occurrences in one routine.
	localDaemonSetPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kvisor", Namespace: "castai-agent",
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "kvisor", APIVersion: "apps/v1"}},
			Labels:          map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
		},
		Spec: corev1.PodSpec{NodeName: vn.Name},
	}
	var calls []string
	mainClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		cleanupTestVirtualNode(vn.Name),
		localDaemonSetPod,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: vn.Name, Labels: map[string]string{consts.RemoteClusterID: string(cleanupRemoteID)},
		}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: "virtual-kubelet", Namespace: cleanupTenantNS, Labels: vkforge.VirtualKubeletLabels(vn),
		}},
	).Build()
	edgeClient := orderedDeletionClient{
		Client: testRemoteClient(scheme,
			testShadowPod("kvisor", "castai-agent", vn.Name, time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)),
		),
		calls: &calls,
	}
	vnr := &VirtualNodeReconciler{
		Client:         orderedDeletionClient{Client: mainClient, calls: &calls},
		Scheme:         scheme,
		HomeClusterID:  cleanupHomeClusterID,
		EventsRecorder: record.NewFakeRecorder(20),
		remoteClientFactory: func(context.Context, *offloadingv1beta1.VirtualNode) (client.Client, error) {
			return edgeClient, nil
		},
	}

	r.NoError((&DeletionRoutine{vnr: vnr}).deleteVirtualKubelet(ctx, vn))
	requireShadowPod(t, ctx, edgeClient, "kvisor", "castai-agent", false)
	r.Equal([]string{"Pod", "Node", "ShadowPod", "Deployment"}, calls)
}

func TestDeletionRoutineDrainsWhenLocalNodeAlreadyAbsent(t *testing.T) {
	t.Parallel()

	r := require.New(t)
	ctx := context.Background()
	scheme := cleanupTestScheme(t)
	vn := cleanupTestVirtualNode("cast-absent")
	vn.DeletionTimestamp = ptrNow()

	// No local Node is created: this is the race where omni deleted it first.
	// The DaemonSet offloaded Pod must nevertheless be removed by drainNode.
	localDaemonSetPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kvisor", Namespace: "castai-agent",
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "kvisor", APIVersion: "apps/v1"}},
			Labels:          map[string]string{consts.LocalPodLabelKey: consts.LocalPodLabelValue},
		},
		Spec: corev1.PodSpec{NodeName: vn.Name},
	}
	mainClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(localDaemonSetPod).Build()
	vnr := &VirtualNodeReconciler{
		Client:         mainClient,
		Scheme:         scheme,
		HomeClusterID:  cleanupHomeClusterID,
		EventsRecorder: record.NewFakeRecorder(20),
		remoteClientFactory: func(context.Context, *offloadingv1beta1.VirtualNode) (client.Client, error) {
			return testRemoteClient(scheme), nil
		},
	}

	r.NoError((&DeletionRoutine{vnr: vnr}).deleteVirtualKubelet(ctx, vn))
	r.ErrorContains(mainClient.Get(ctx, client.ObjectKeyFromObject(localDaemonSetPod), &corev1.Pod{}), "not found")
}

func ptrNow() *metav1.Time {
	now := metav1.Now()
	return &now
}
