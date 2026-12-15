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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/liqotech/liqo/pkg/utils/foreigncluster"
	"github.com/liqotech/liqo/pkg/utils/indexer"
)

const waitForPodTerminationCheckPeriod = 10 * time.Second

// drainNode drains the controlled node using the Eviction API. All the
// PodDisruptionBudget policies set in the home cluster will be respected.
// The implementation is inspired (even if very simplified) by the kubectl
// implementation (https://github.com/kubernetes/kubectl/blob/v0.21.2/pkg/drain/drain.go).
func drainNode(ctx context.Context, cl client.Client, vn *offloadingv1beta1.VirtualNode) error {
	podsToEvict, podsToCleanup, err := getPodsForDeletion(ctx, cl, vn)
	if err != nil {
		klog.Error(err)
		return err
	}

	// Check the foreign cluster status
	fc, err := foreigncluster.GetForeignClusterByID(ctx, cl, vn.Spec.ClusterID)
	if err != nil && !kerrors.IsNotFound(err) {
		klog.Error(err)
		return fmt.Errorf("failed to get foreign cluster %q: %w", vn.Spec.ClusterID, err)
	}

	// Check whether foreigncluster is dead. If fc is nil, we assume the foreign cluster is dead.
	if dead, msg := foreigncluster.IsDead(fc); dead {
		klog.Infof("Force pod deletion: foreign cluster %q is dead: %s", vn.Spec.ClusterID, msg)
		if err := forcePodsDeletion(ctx, cl, podsToEvict); err != nil {
			klog.Error(err)
			return fmt.Errorf("failed to force deletion of pods on virtual node %q: %w", vn.Name, err)
		}
	} else {
		if err := requestShadowPodCleanup(ctx, cl, podsToCleanup); err != nil {
			return err
		}
		if err = evictPods(ctx, cl, podsToEvict); err != nil {
			klog.Error(err)
			return err
		}
		if err := waitPodsForShadowPodCleanup(ctx, cl, podsToCleanup); err != nil {
			return err
		}
	}

	return nil
}

// getPodsForDeletion lists the pods that are running on our virtual node.
func getPodsForDeletion(ctx context.Context, cl client.Client,
	vn *offloadingv1beta1.VirtualNode) (podsToEvict, podsToCleanup *corev1.PodList, err error) {
	podList := &corev1.PodList{}
	err = cl.List(ctx, podList, &client.ListOptions{
		FieldSelector: client.MatchingFieldsSelector{
			Selector: fields.OneTermEqualSelector(indexer.FieldNodeNameFromPod, vn.Name),
		},
		LabelSelector: client.MatchingLabelsSelector{
			Selector: labels.SelectorFromSet(map[string]string{
				consts.LocalPodLabelKey: consts.LocalPodLabelValue,
			}),
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("listing pods for drain of virtual node %q: %w", vn.Name, err)
	}

	podsToEvict = &corev1.PodList{}
	podsToCleanup = &corev1.PodList{}
	for i := range podList.Items {
		if isDaemonSetPod(&podList.Items[i]) || isMirrorPod(&podList.Items[i]) {
			podsToCleanup.Items = append(podsToCleanup.Items, podList.Items[i])
			continue
		}
		podsToEvict.Items = append(podsToEvict.Items, podList.Items[i])
	}

	klog.Infof("Drain node %s -> %d pods to evict and %d pods for remote cleanup",
		vn.Name, len(podsToEvict.Items), len(podsToCleanup.Items))
	for i := range podsToEvict.Items {
		klog.V(4).Infof("Drain node %s -> pod %v/%v found",
			podsToEvict.Items[i].Spec.NodeName, podsToEvict.Items[i].Namespace, podsToEvict.Items[i].Name)
	}
	return podsToEvict, podsToCleanup, nil
}

func requestShadowPodCleanup(ctx context.Context, cl client.Client, podList *corev1.PodList) error {
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.Annotations[consts.ShadowPodCleanupRequestedAnnotationKey] == consts.ShadowPodCleanupAnnotationValueTrue {
			continue
		}

		updated := pod.DeepCopy()
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		updated.Annotations[consts.ShadowPodCleanupRequestedAnnotationKey] = consts.ShadowPodCleanupAnnotationValueTrue
		if err := cl.Patch(ctx, updated, client.MergeFrom(pod)); err != nil {
			return fmt.Errorf("requesting shadowpod cleanup for pod %q: %w", client.ObjectKeyFromObject(pod), err)
		}
		klog.Infof("Requested remote cleanup for pod %s/%s", pod.Namespace, pod.Name)
	}
	return nil
}

func waitPodsForShadowPodCleanup(ctx context.Context, cl client.Client, podList *corev1.PodList) error {
	for i := range podList.Items {
		pod := &podList.Items[i]
		if err := wait.PollUntilContextCancel(ctx, waitForPodTerminationCheckPeriod, true,
			func(ctx context.Context) (bool, error) {
				updated := &corev1.Pod{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(pod), updated); err != nil {
					if kerrors.IsNotFound(err) {
						return false, fmt.Errorf("pod %q disappeared before remote cleanup acknowledgment", client.ObjectKeyFromObject(pod))
					}
					return false, err
				}
				if updated.UID != pod.UID {
					return false, fmt.Errorf("pod %q was recreated before remote cleanup acknowledgment", client.ObjectKeyFromObject(pod))
				}
				completed := updated.Annotations[consts.ShadowPodCleanupCompletedAnnotationKey] == consts.ShadowPodCleanupAnnotationValueTrue
				if !completed {
					klog.V(4).Infof("Waiting for remote cleanup acknowledgment for pod %s/%s", pod.Namespace, pod.Name)
				}
				return completed, nil
			}); err != nil {
			return fmt.Errorf("waiting for shadowpod cleanup of pod %q: %w", client.ObjectKeyFromObject(pod), err)
		}
		klog.Infof("Remote cleanup completed for pod %s/%s", pod.Namespace, pod.Name)
	}
	return nil
}

// evictPods performs the eviction of the provided list of pods in parallel, waiting for their deletion.
func evictPods(ctx context.Context, cl client.Client, podList *corev1.PodList) error {
	for i := range podList.Items {
		if err := evictPod(ctx, cl, &podList.Items[i]); err != nil {
			return err
		}
	}

	for i := range podList.Items {
		if err := waitPodForDelete(ctx, cl, &podList.Items[i]); err != nil {
			return err
		}
	}

	return nil
}

// evictPod evicts the provided pod and waits for its deletion.
func evictPod(ctx context.Context, cl client.Client, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
		DeleteOptions: &metav1.DeleteOptions{},
	}

	if err := cl.SubResource("eviction").Create(ctx, pod, eviction); err != nil {
		return err
	}

	klog.V(4).Infof("Drain node %s -> pod %v/%v eviction started", pod.Spec.NodeName, pod.Namespace, pod.Name)

	return nil
}

func forcePodsDeletion(ctx context.Context, cl client.Client, podList *corev1.PodList) error {
	for i := range podList.Items {
		pod := &podList.Items[i]
		klog.Infof("Force deletion of pod %s/%s", pod.Namespace, pod.Name)

		if err := cl.Delete(ctx, pod, &client.DeleteOptions{
			GracePeriodSeconds: new(int64), // Delete immediately orphan pod.
		}); err != nil && !kerrors.IsNotFound(err) {
			klog.Errorf("Failed to delete pod %s/%s: %v", pod.Namespace, pod.Name, err)
			return err
		}
	}

	return nil
}

// waitForDelete waits for the pod deletion.
func waitPodForDelete(ctx context.Context, cl client.Client, pod *corev1.Pod) error {
	//nolint:staticcheck // Waiting for PollWithContextCancel implementation.
	return wait.PollImmediateInfinite(waitForPodTerminationCheckPeriod, func() (bool, error) {
		klog.Infof("Drain node %s -> pod %v/%v waiting for deletion", pod.Spec.NodeName, pod.Namespace, pod.Name)
		updatedPod := &corev1.Pod{}
		err := cl.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}, updatedPod)
		if kerrors.IsNotFound(err) || pod.ObjectMeta.UID != updatedPod.ObjectMeta.UID {
			klog.Infof("Drain node %s -> pod %v/%v successfully deleted", pod.Spec.NodeName, pod.Namespace, pod.Name)
			return true, nil
		}
		if err != nil {
			klog.Error(err)
			return false, err
		}
		return false, nil
	})
}

func isDaemonSetPod(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

func isMirrorPod(pod *corev1.Pod) bool {
	_, ok := pod.Annotations[corev1.MirrorPodAnnotationKey]
	return ok
}
