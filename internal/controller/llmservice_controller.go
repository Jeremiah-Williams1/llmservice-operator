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
	"fmt"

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

// buildResourceRequirements assembles CPU/memory requests plus, when
// gpuCount > 0, a GPU request+limit under nvidia.com/gpu. GPUs are set in
// BOTH requests and limits, and must be equal: unlike CPU/memory, GPUs
// aren't a shareable or burstable resource under the default Kubernetes
// device-plugin model — a pod gets a whole GPU or it doesn't (this is the
// exact constraint Project 3's scheduling work exists to work around).
func buildResourceRequirements(cpuRequest, memoryRequest string, gpuCount int32) corev1.ResourceRequirements {
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpuRequest),
		corev1.ResourceMemory: resource.MustParse(memoryRequest),
	}

	if gpuCount <= 0 {
		return corev1.ResourceRequirements{Requests: requests}
	}

	gpuQuantity := resource.MustParse(fmt.Sprintf("%d", gpuCount))
	requests["nvidia.com/gpu"] = gpuQuantity
	limits := corev1.ResourceList{
		"nvidia.com/gpu": gpuQuantity,
	}

	return corev1.ResourceRequirements{Requests: requests, Limits: limits}
}

// LLMServiceReconciler reconciles a LLMService object
type LLMServiceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps.jerremiah.dev,resources=llmservices/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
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

	// --- Resolve desired values, once, before touching any child object ---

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

	if desiredMax < desiredMin {
		desiredMax = desiredMin
	}

	// CPURequest has a static CRD-level default ("100m"), so by the time we
	// see it here it should never be empty — but guard anyway since this
	// object could have been created before the field/default existed.
	cpuRequest := llmService.Spec.CPURequest
	if cpuRequest == "" {
		cpuRequest = "100m"
	}

	// Same reasoning applies to Image, MemoryRequest, and Port: CRD-level
	// defaults cover new objects, these guards cover objects created before
	// the fields existed.
	image := llmService.Spec.Image
	if image == "" {
		image = "vllm/vllm-openai:latest"
	}

	memoryRequest := llmService.Spec.MemoryRequest
	if memoryRequest == "" {
		memoryRequest = "2Gi"
	}

	servingPort := llmService.Spec.Port
	if servingPort == 0 {
		servingPort = 8000
	}

	var gpuCount int32 = 0
	if llmService.Spec.GPUCount != nil {
		gpuCount = *llmService.Spec.GPUCount
	}

	// vLLM's startup args: --model is always required; --tensor-parallel-size
	// is only meaningful (and only passed) when the model is actually being
	// split across more than one GPU. Passing tp=1 is harmless to vLLM but
	// implies a multi-GPU setup that isn't there, so we omit it.
	containerArgs := []string{"--model", llmService.Spec.Model}
	if gpuCount > 1 {
		containerArgs = append(containerArgs, "--tensor-parallel-size", fmt.Sprintf("%d", gpuCount))
	}

	labels := map[string]string{"app": llmService.Name}

	// --- Deployment: create-or-update, single source of truth for its shape ---

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      llmService.Name,
			Namespace: llmService.Namespace,
		},
	}

	deployResult, err := controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		deployment.Spec.Replicas = llmService.Spec.Replicas
		deployment.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: labels,
		}
		deployment.Spec.Template = corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: labels,
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "vllm",
						Image: image,
						Args:  containerArgs,
						Ports: []corev1.ContainerPort{
							{ContainerPort: servingPort},
						},
						Resources: buildResourceRequirements(cpuRequest, memoryRequest, gpuCount),
						// ReadinessProbe waits for vLLM to report healthy before the
						// pod is considered ready — this is what makes Status.Phase
						// below reflect reality instead of "container started".
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/health",
									Port: intstr.FromInt32(servingPort),
								},
							},
							InitialDelaySeconds: 10,
							PeriodSeconds:       5,
							FailureThreshold:    3,
						},
					},
				},
			},
		}
		return controllerutil.SetControllerReference(&llmService, deployment, r.Scheme)
	})
	if err != nil {
		log.Error(err, "unable to create or update Deployment", "deployment", deployment.Name)
		return ctrl.Result{}, err
	}
	if deployResult != controllerutil.OperationResultNone {
		log.Info("reconciled Deployment", "deployment", deployment.Name, "result", deployResult)
	}

	// --- Service: same create-or-update pattern ---

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      llmService.Name,
			Namespace: llmService.Namespace,
		},
	}

	svcResult, err := controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		service.Spec.Selector = labels
		service.Spec.Type = corev1.ServiceTypeNodePort
		if len(service.Spec.Ports) == 0 {
			service.Spec.Ports = []corev1.ServicePort{
				{
					Port:       servingPort,
					TargetPort: intstr.FromInt32(servingPort),
				},
			}
		} else {
			service.Spec.Ports[0].Port = servingPort
			service.Spec.Ports[0].TargetPort = intstr.FromInt32(servingPort)
		}
		return controllerutil.SetControllerReference(&llmService, service, r.Scheme)
	})
	if err != nil {
		log.Error(err, "unable to create or update Service", "service", service.Name)
		return ctrl.Result{}, err
	}
	if svcResult != controllerutil.OperationResultNone {
		log.Info("reconciled Service", "service", service.Name, "result", svcResult)
	}

	// --- ScaledObject: same create-or-update pattern ---

	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      llmService.Name,
			Namespace: llmService.Namespace,
		},
	}

	kedaResult, err := controllerutil.CreateOrUpdate(ctx, r.Client, scaledObject, func() error {
		scaledObject.Spec.ScaleTargetRef = &kedav1alpha1.ScaleTarget{
			Name: deployment.Name,
			Kind: "Deployment",
		}
		scaledObject.Spec.PollingInterval = ptr.To[int32](5)
		scaledObject.Spec.CooldownPeriod = ptr.To[int32](5)
		scaledObject.Spec.MinReplicaCount = ptr.To(desiredMin)
		scaledObject.Spec.MaxReplicaCount = ptr.To(desiredMax)
		if len(scaledObject.Spec.Triggers) == 0 {
			scaledObject.Spec.Triggers = []kedav1alpha1.ScaleTriggers{
				{
					Type: "cpu",
					Metadata: map[string]string{
						"type":  "Utilization",
						"value": "50",
					},
				},
			}
		}
		return controllerutil.SetControllerReference(&llmService, scaledObject, r.Scheme)
	})
	if err != nil {
		log.Error(err, "unable to create or update ScaledObject", "scaledObject", scaledObject.Name)
		return ctrl.Result{}, err
	}
	if kedaResult != controllerutil.OperationResultNone {
		log.Info("reconciled ScaledObject", "scaledObject", scaledObject.Name, "result", kedaResult)
	}

	// --- Status: reflect real observed readiness of the Deployment ---

	var readyDeployment appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: llmService.Name, Namespace: llmService.Namespace}, &readyDeployment); err != nil {
		log.Error(err, "unable to re-fetch Deployment for status check")
		return ctrl.Result{}, err
	}

	desiredReplicas := desiredMin
	if llmService.Spec.Replicas != nil {
		desiredReplicas = *llmService.Spec.Replicas
	}

	if readyDeployment.Status.ReadyReplicas == desiredReplicas {
		llmService.Status.Phase = "Ready"
	} else {
		llmService.Status.Phase = "Pending"
	}

	if err := r.Status().Update(ctx, &llmService); err != nil {
		log.Error(err, "unable to update LLMService status")
		return ctrl.Result{}, err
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
