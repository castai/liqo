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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	liqov1beta1 "github.com/liqotech/liqo/apis/core/v1beta1"
	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	kubeconfigutils "github.com/liqotech/liqo/pkg/utils/kubeconfig"
	vkpodforge "github.com/liqotech/liqo/pkg/virtualKubelet/forge"
)

const (
	shadowPodCleanupInterval = 5 * time.Minute
	shadowPodOrphanAge       = 30 * time.Minute
)

// remoteClientForVirtualNode builds a client for the edge API associated with a
// VirtualNode. The local-kubeconfig identity Secret also grants read/write access
// to that virtual kubelet's remote ShadowPods.
func (r *VirtualNodeReconciler) remoteClientForVirtualNode(
	ctx context.Context, virtualNode *offloadingv1beta1.VirtualNode,
) (client.Client, error) {
	if virtualNode.Spec.KubeconfigSecretRef == nil || virtualNode.Spec.KubeconfigSecretRef.Name == "" {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), "virtual-node-kubeconfig")
	}

	var secret corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{
		Name:      virtualNode.Spec.KubeconfigSecretRef.Name,
		Namespace: virtualNode.Namespace,
	}, &secret); err != nil {
		return nil, fmt.Errorf("getting remote kubeconfig secret: %w", err)
	}

	config, err := kubeconfigutils.BuildConfigFromSecret(&secret)
	if err != nil {
		return nil, fmt.Errorf("building remote config: %w", err)
	}
	cl, err := client.New(config, client.Options{Scheme: r.Scheme})
	if err != nil {
		return nil, fmt.Errorf("creating remote client: %w", err)
	}
	return cl, nil
}

func (r *VirtualNodeReconciler) newRemoteClient(
	ctx context.Context, virtualNode *offloadingv1beta1.VirtualNode,
) (client.Client, error) {
	if r.remoteClientFactory != nil {
		return r.remoteClientFactory(ctx, virtualNode)
	}
	return r.remoteClientForVirtualNode(ctx, virtualNode)
}

// cleanupOrphanedShadowPods removes remote ShadowPods whose VirtualNode and
// originating local Pod are gone. It covers historical orphans, DaemonSet
// reflections and any drain interrupted by an external VirtualNode deletion.
// Unknown or recently created reflections are deliberately preserved.
func (r *VirtualNodeReconciler) cleanupOrphanedShadowPods(ctx context.Context, virtualNode *offloadingv1beta1.VirtualNode) error {
	remoteClient, err := r.newRemoteClient(ctx, virtualNode)
	if apierrors.IsNotFound(err) {
		// A remote identity Secret is created before the VirtualNode in normal use,
		// but its absence must not make a live VirtualNode unreconcilable.
		return nil
	}
	if err != nil {
		return fmt.Errorf("getting remote client: %w", err)
	}

	var virtualNodes offloadingv1beta1.VirtualNodeList
	if err := r.List(ctx, &virtualNodes, client.InNamespace(virtualNode.Namespace)); err != nil {
		return fmt.Errorf("listing virtual nodes: %w", err)
	}
	virtualNodesByName := make(map[string]struct{}, len(virtualNodes.Items))
	for i := range virtualNodes.Items {
		virtualNodesByName[virtualNodes.Items[i].Name] = struct{}{}
	}

	var localPods corev1.PodList
	if err := r.List(ctx, &localPods, client.MatchingLabels{
		consts.LocalPodLabelKey: consts.LocalPodLabelValue,
	}); err != nil {
		return fmt.Errorf("listing offloaded pods: %w", err)
	}

	deleted, err := deleteRemoteShadowPods(ctx, remoteClient, r.HomeClusterID, virtualNode.Spec.ClusterID,
		func(shadowPod *offloadingv1beta1.ShadowPod) (bool, error) {
			nodeName := shadowPod.Labels[vkpodforge.LiqoOriginClusterNodeName]
			if nodeName == "" {
				return false, nil
			}
			if _, exists := virtualNodesByName[nodeName]; exists {
				return false, nil
			}
			if shadowPod.CreationTimestamp.IsZero() || r.now().Sub(shadowPod.CreationTimestamp.Time) < shadowPodOrphanAge {
				return false, nil
			}

			for i := range localPods.Items {
				// Namespace translation is intentionally ignored: a VirtualNode cannot have
				// two local offloaded Pods with the same name on the same node.
				if localPods.Items[i].Name == shadowPod.Name && localPods.Items[i].Spec.NodeName == nodeName {
					return false, nil
				}
			}
			return true, nil
		})
	if err != nil {
		return fmt.Errorf("deleting orphaned shadow pods: %w", err)
	}
	if deleted > 0 {
		klog.Infof("Deleted %d orphaned shadow pods from cluster %q", deleted, virtualNode.Spec.ClusterID)
	}
	return nil
}

// deleteShadowPodsForVirtualNode removes all remote ShadowPods owned by a VirtualNode
// regardless of their phase or of the local drain state. It is a direct safety net for
// local Node deletion races and does not rely on local DaemonSet pods being evicted.
func (r *VirtualNodeReconciler) deleteShadowPodsForVirtualNode(ctx context.Context, virtualNode *offloadingv1beta1.VirtualNode) error {
	remoteClient, err := r.newRemoteClient(ctx, virtualNode)
	if apierrors.IsNotFound(err) {
		// Credential Secret deletion may race this finalization. The periodic cleanup
		// can still reach the same edge through another live VirtualNode.
		return nil
	}
	if err != nil {
		return fmt.Errorf("getting remote client: %w", err)
	}

	deleted, err := deleteRemoteShadowPods(ctx, remoteClient, r.HomeClusterID, virtualNode.Spec.ClusterID,
		func(shadowPod *offloadingv1beta1.ShadowPod) (bool, error) {
			return shadowPod.Labels[vkpodforge.LiqoOriginClusterNodeName] == virtualNode.Name, nil
		})
	if err != nil {
		return fmt.Errorf("deleting shadow pods of virtual node %q: %w", virtualNode.Name, err)
	}
	if deleted > 0 {
		klog.Infof("Deleted %d shadow pods of virtual node %q from cluster %q", deleted, virtualNode.Name, virtualNode.Spec.ClusterID)
	}
	return nil
}

func deleteRemoteShadowPods(
	ctx context.Context, remoteClient client.Client,
	originClusterID, destinationClusterID liqov1beta1.ClusterID,
	shouldDelete func(*offloadingv1beta1.ShadowPod) (bool, error),
) (int, error) {
	var shadowPods offloadingv1beta1.ShadowPodList
	if err := remoteClient.List(ctx, &shadowPods, client.MatchingLabels{
		vkpodforge.LiqoOriginClusterIDKey:      string(originClusterID),
		vkpodforge.LiqoDestinationClusterIDKey: string(destinationClusterID),
	}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("listing shadow pods: %w", err)
	}

	var deleted int
	var errs []error
	for i := range shadowPods.Items {
		shadowPod := &shadowPods.Items[i]
		remove, err := shouldDelete(shadowPod)
		if err != nil {
			errs = append(errs, fmt.Errorf("evaluating shadow pod %s/%s: %w", shadowPod.Namespace, shadowPod.Name, err))
			continue
		}
		if !remove {
			continue
		}
		if err := remoteClient.Delete(ctx, shadowPod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			// Continue with unrelated cleanup and aggregate failures for the retry queue.
			errs = append(errs, fmt.Errorf("deleting shadow pod %s/%s: %w", shadowPod.Namespace, shadowPod.Name, err))
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

func (r *VirtualNodeReconciler) now() time.Time {
	if r.timeNow != nil {
		return r.timeNow()
	}
	return time.Now()
}
