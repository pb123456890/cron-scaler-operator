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
	"encoding/json"
	"fmt"
	v1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1alpha1 "github.com/pb123456890/deploy-scaler/api/v1alpha1"
)

var logger = ctrl.Log.WithName("scaler_controller")

type originalInfo struct {
	Name      string `json:"name"`
	NameSpace string `json:"nameSpace"`
	Replicas  int32  `json:"replicas"`
}

// ScalerReconciler reconciles a Scaler object
type ScalerReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=api.scaler.com,resources=scalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=api.scaler.com,resources=scalers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=api.scaler.com,resources=scalers/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Scaler object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/reconcile
func (r *ScalerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	_ = logf.FromContext(ctx)

	log := logger.WithValues("Request.Namespace", req.Namespace, "Request.Name", req.Name)
	log.Info("Reconcile called")

	// 创建一个scaler实例
	scaler := &apiv1alpha1.Scaler{}
	err := r.Get(ctx, req.NamespacedName, scaler)
	if err != nil {
		// 如果没有发现这个scaler实例，我们就用client.IgnoreNotFound忽略错误，让进程不中断
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if scaler.Status.Status == "" {
		scaler.Status.Status = apiv1alpha1.PENDING
		err := r.Status().Update(ctx, scaler)
		if err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	err = StoreOriginalReplicasToAnnotations(scaler, r, ctx)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	startTime := scaler.Spec.Start
	endTime := scaler.Spec.End
	replicas := scaler.Spec.Replicas

	finalizer := "scalers.api.scaler.com"

	currentHour := time.Now().Local().Hour()
	log.Info(fmt.Sprintf("currentTime: %d", currentHour))

	if scaler.ObjectMeta.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(scaler, finalizer) {
			controllerutil.AddFinalizer(scaler, finalizer)
			log.Info("have added finalizer")
			err := r.Update(ctx, scaler)
			if err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		// 从startTime开始，endTime为止
		if currentHour >= startTime && currentHour < endTime {
			if scaler.Status.Status != apiv1alpha1.SCALED {
				log.Info("starting to call scaleDeployment")
				err := scalerDeployment(scaler, r, ctx, replicas)
				if err != nil {
					return ctrl.Result{}, err
				}
			}
		} else {
			if scaler.Status.Status == apiv1alpha1.SCALED {
				err := RestoreOriginalReplicas(scaler, r, ctx)
				if err != nil {
					return ctrl.Result{}, err
				}
			}
		}
	} else {
		err := RestoreOriginalReplicas(scaler, r, ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		controllerutil.RemoveFinalizer(scaler, finalizer)
		err = r.Update(ctx, scaler)
		if err != nil {
			return ctrl.Result{}, err
		}
		log.Info("have removed finalizer")
	}

	return ctrl.Result{RequeueAfter: time.Duration(10 * time.Second)}, nil
}

func scalerDeployment(scaler *apiv1alpha1.Scaler, r *ScalerReconciler, ctx context.Context, replicas int32) error {
	// 从scaler实例遍历deployments
	for _, deployment := range scaler.Spec.Deployments {
		// 创建一个新的deployment实例
		deploy := &v1.Deployment{}
		err := r.Get(ctx, types.NamespacedName{
			Name:      deployment.Name,
			Namespace: deployment.Namespace,
		}, deploy)
		if err != nil {
			return err
		}

		// 判断当前k8s集群中的deployment副本数是否等于scaler中指定的副本数
		if *deploy.Spec.Replicas != replicas {
			*deploy.Spec.Replicas = replicas
			err := r.Update(ctx, deploy)
			if err != nil {
				scaler.Status.Status = apiv1alpha1.FAILED
				r.Status().Update(ctx, scaler)
				return err
			}
			scaler.Status.Status = apiv1alpha1.SCALED
			r.Status().Update(ctx, scaler)
		}
	}
	return nil
}

func StoreOriginalReplicasToAnnotations(scaler *apiv1alpha1.Scaler, r *ScalerReconciler, ctx context.Context) error {
	annotations := scaler.ObjectMeta.Annotations
	if annotations == nil {
		annotations = make(map[string]string) // 关键！
	}
	logger.Info("store original deployment info")
	for _, nameAndNamespace := range scaler.Spec.Deployments {
		if _, ok := annotations["scaler/"+nameAndNamespace.Name]; ok {
			continue
		}
		deployment := &v1.Deployment{}
		err := r.Get(ctx, types.NamespacedName{
			Name:      nameAndNamespace.Name,
			Namespace: nameAndNamespace.Namespace,
		}, deployment)
		if err != nil {
			return err
		}
		if *deployment.Spec.Replicas != scaler.Spec.Replicas {
			logger.Info("add original state to originalDeploymentInfo map")
			info := originalInfo{
				Name:      deployment.Name,
				NameSpace: deployment.Namespace,
				Replicas:  *deployment.Spec.Replicas,
			}
			infoJson, err := json.Marshal(info)
			if err != nil {
				return err
			}
			annotations["scaler/"+deployment.Name] = string(infoJson)
		}
	}
	// 更新scaler的annotations
	scaler.ObjectMeta.Annotations = annotations
	return r.Update(ctx, scaler)
}

func RestoreOriginalReplicas(scaler *apiv1alpha1.Scaler, r *ScalerReconciler, ctx context.Context) error {
	logger.Info("restore deployment original replicas")

	for key, infoJson := range scaler.ObjectMeta.Annotations {
		if !strings.HasPrefix(key, "scaler/") {
			continue // 跳过非本程序的 annotation
		}
		var info originalInfo
		if err := json.Unmarshal([]byte(infoJson), &info); err != nil {
			continue // 格式不对，跳过
		}
		deploy := &v1.Deployment{}
		err := r.Get(ctx, types.NamespacedName{
			Name:      info.Name,
			Namespace: info.NameSpace,
		}, deploy)
		if err != nil {
			return err
		}
		if *deploy.Spec.Replicas != info.Replicas { // 只在需要时 Update
			deploy.Spec.Replicas = &info.Replicas // 避免 nil panic
			if err := r.Update(ctx, deploy); err != nil {
				return err
			}
		}
		delete(scaler.ObjectMeta.Annotations, key)
	}
	scaler.Status.Status = apiv1alpha1.RESTORED
	return r.Status().Update(ctx, scaler)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ScalerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&apiv1alpha1.Scaler{}).
		Named("scaler").
		Complete(r)
}
