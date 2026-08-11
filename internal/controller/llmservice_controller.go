/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	appsv1alpha1 "github.com/Jeremiah-Williams1/llmservice-operator/api/v1alpha1"
	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LLMServiceReconciler reconciles a LLMService object
type LLMServiceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the LLMService object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/reconcile
func (r *LLMServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var llmService appsv1alpha1.LLMService
	err := r.Get(ctx, req.NamespacedName, &llmService)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("LLMService deleted, nothing to do", "name", req.Name)
			return ctrl.Result{}, nil
		}
		log.Error(err, "Unable to get LLMservice")
		return ctrl.Result{}, err
	}

	var desiredMin, desiredMax int32 = 1, 1
	if llmService.Spec.Replicas != nil {
		desiredMin = *llmService.Spec.Replicas
		desiredMax = *llmService.Spec.Replicas
	}

	if llmService.Spec.Scaling != nil {
		if llmService.Spec.Scaling.Min != nil {
			desiredMin = *llmService.Spec.Scaling.Min
		}
		if llmService.Spec.Scaling.Max != nil {
			desiredMax = *llmService.Spec.Scaling.Max
		}
	}

	labels := map[string]string{"app": llmService.Name}

	// Checking or Creating the Deployment for the LLMService
	found := &appsv1.Deployment{}
	err = r.Get(ctx, types.NamespacedName{Name: llmService.Name, Namespace: llmService.Namespace}, found)
	if err != nil {
		if apierrors.IsNotFound(err) {
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      llmService.Name,
					Namespace: llmService.Namespace,
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: llmService.Spec.Replicas,
					Selector: &metav1.LabelSelector{
						MatchLabels: labels,
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: labels,
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "nginx",
									Image: "nginx",
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("100m"),
										},
									},
								},
							},
						},
					},
				},
			}

			if err := controllerutil.SetControllerReference(&llmService, deployment, r.Scheme); err != nil {
				log.Error(err, "unable to set owner reference")
				return ctrl.Result{}, err
			}

			if err := r.Create(ctx, deployment); err != nil {
				log.Error(err, "unable to create Deployment", "deployment", deployment.Name)
				return ctrl.Result{}, err
			}
			log.Info("created Deployment", "deployment", deployment.Name)
			return ctrl.Result{}, nil
		}

		log.Error(err, "unable to get Deployment")
		return ctrl.Result{}, err
	}

	log.Info("Deployment already exists, nothing to do yet", "deployment", found.Name)

	// Checking or Creating the service for the llmService
	svc := &corev1.Service{}
	err = r.Get(ctx, types.NamespacedName{Name: llmService.Name, Namespace: llmService.Namespace}, svc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      llmService.Name,
					Namespace: llmService.Namespace,
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Port:       80,
							TargetPort: intstr.FromInt(80),
						},
					},
					Selector: labels,
					Type:     "NodePort",
				},
			}

			if err := controllerutil.SetControllerReference(&llmService, service, r.Scheme); err != nil {
				log.Error(err, "unable to set owner reference")
				return ctrl.Result{}, err
			}

			if err := r.Create(ctx, service); err != nil {
				log.Error(err, "unable to create service", "Service", service.Name)
				return ctrl.Result{}, err
			}
			log.Info("created Service", "Service", service.Name)
			return ctrl.Result{}, nil
		}

		log.Error(err, "unable to get Service")
		return ctrl.Result{}, err
	}

	// Checking Or Creating the ScaledObject
	keda := &kedav1alpha1.ScaledObject{}
	err = r.Get(ctx, types.NamespacedName{Name: llmService.Name, Namespace: llmService.Namespace}, keda)
	if err != nil {
		if apierrors.IsNotFound(err) {
			desiredKeda := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      llmService.Name,
					Namespace: llmService.Namespace,
				},
				Spec: kedav1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &kedav1alpha1.ScaleTarget{
						Name: found.Name,   // found = your Deployment, fetched earlier
						Kind: "Deployment", // hardcoded, not found.Kind (often empty)
					},
					PollingInterval: ptr.To[int32](5),
					CooldownPeriod:  ptr.To[int32](5),
					MinReplicaCount: ptr.To(desiredMin),
					MaxReplicaCount: ptr.To(desiredMax),
					Triggers: []kedav1alpha1.ScaleTriggers{
						{
							Type: "cpu",
							Metadata: map[string]string{
								"type":  "Utilization",
								"value": "50",
							},
						},
					},
				},
			}

			if err := controllerutil.SetControllerReference(&llmService, desiredKeda, r.Scheme); err != nil {
				log.Error(err, "unable to set owner reference")
				return ctrl.Result{}, err
			}

			if err := r.Create(ctx, desiredKeda); err != nil {
				log.Error(err, "unable to create ScaledObject", "ScaledObject", desiredKeda.Name)
				return ctrl.Result{}, err
			}
			log.Info("created ScaledObject", "ScaledObject", desiredKeda.Name)
			return ctrl.Result{}, nil
		}

		log.Error(err, "unable to get ScaledObject")
		return ctrl.Result{}, err
	}

	// ScaledObject already exists — compare actual values, not pointers, and update only if changed
	needsUpdate := false

	if keda.Spec.MinReplicaCount == nil || *keda.Spec.MinReplicaCount != desiredMin {
		keda.Spec.MinReplicaCount = ptr.To(desiredMin)
		needsUpdate = true
	}
	if keda.Spec.MaxReplicaCount == nil || *keda.Spec.MaxReplicaCount != desiredMax {
		keda.Spec.MaxReplicaCount = ptr.To(desiredMax)
		needsUpdate = true
	}

	if needsUpdate {
		if err := r.Update(ctx, keda); err != nil {
			log.Error(err, "unable to update ScaledObject", "ScaledObject", keda.Name)
			return ctrl.Result{}, err
		}
		log.Info("updated ScaledObject", "ScaledObject", keda.Name)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *LLMServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&appsv1alpha1.LLMService{}).
		Owns(&appsv1.Deployment{}).
		Owns(&kedav1alpha1.ScaledObject{}).
		Owns(&corev1.Service{}).
		Named("llmservice").
		Complete(r)
}
