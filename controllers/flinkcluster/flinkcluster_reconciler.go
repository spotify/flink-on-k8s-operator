/*
Copyright 2019 Google LLC.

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

package flinkcluster

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"

	"github.com/go-logr/logr"
	"github.com/hashicorp/go-version"
	v1beta1 "github.com/spotify/flink-on-k8s-operator/apis/flinkcluster/v1beta1"
	"github.com/spotify/flink-on-k8s-operator/internal/batchscheduler"
	schedulerTypes "github.com/spotify/flink-on-k8s-operator/internal/batchscheduler/types"
	"github.com/spotify/flink-on-k8s-operator/internal/flink"
	"github.com/spotify/flink-on-k8s-operator/internal/model"
	"github.com/spotify/flink-on-k8s-operator/internal/util"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// ClusterReconciler takes actions to drive the observed state towards the
// desired state.
type ClusterReconciler struct {
	k8sClient   client.Client
	flinkClient *flink.Client
	observed    ObservedClusterState
	desired     model.DesiredClusterState
	recorder    record.EventRecorder
}

const JobCheckInterval = 10 * time.Second

var requeueResult = ctrl.Result{RequeueAfter: JobCheckInterval, Requeue: true}

// Compares the desired state and the observed state, if there is a difference,
// takes actions to drive the observed state towards the desired state.
func (reconciler *ClusterReconciler) reconcile(ctx context.Context) (ctrl.Result, error) {
	var err error
	log := logr.FromContextOrDiscard(ctx)

	// Child resources of the cluster CR will be automatically reclaimed by K8S.
	if reconciler.observed.cluster == nil {
		log.Info("The cluster has been deleted, no action to take")
		return ctrl.Result{}, nil
	}

	// Handle deletion before ensuring the finalizer so manual removal remains a reliable escape
	// hatch when deletion cannot complete normally.
	if reconciler.observed.cluster.DeletionTimestamp != nil {
		return reconciler.reconcileDeletion(ctx)
	}

	if reconciler.observed.cluster.IsHighAvailabilityEnabled() {
		added, err := reconciler.ensureFinalizer(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if added {
			// The patch bumps the object's resourceVersion and enqueues a watch event. Return
			// before taking any Flink-side action so that the reconcile scheduled by this write
			// cannot observe a status that predates an action taken after it.
			log.Info("Added JobManager shutdown finalizer, waiting for the change to settle")
			return ctrl.Result{Requeue: true, RequeueAfter: 5 * time.Second}, nil
		}
	}

	if shouldUpdateCluster(&reconciler.observed) {
		log.Info("The cluster update is in progress")
	}

	err = reconciler.reconcileBatchScheduler()
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileConfigMap(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileFlinkNativeConfigMaps(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcilePodDisruptionBudget(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileJobManagerStatefulSet(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileJobManagerService(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileJobManagerIngress(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileTaskManagerStatefulSet(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileTaskManagerDeployment(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileHorizontalPodAutoscaler(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcileTaskManagerService(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = reconciler.reconcilePersistentVolumeClaims(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	result, err := reconciler.reconcileJob(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	return result, nil
}

// reconcileDeletion waits for the JobManager to actually terminate, then removes the finalizer so
// deletion of the FlinkCluster can complete. It's a no-op if the finalizer isn't present (e.g.
// non-HA clusters).
func (reconciler *ClusterReconciler) reconcileDeletion(ctx context.Context) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)
	cluster := reconciler.observed.cluster

	if !controllerutil.ContainsFinalizer(cluster, v1beta1.JobManagerShutdownFinalizer) {
		return ctrl.Result{}, nil
	}

	// Claim ownership of any Flink-native ConfigMaps discovered while waiting for the JobManager
	// to terminate, so ones created after deletion started aren't left orphaned once the
	// finalizer is removed and the cluster is garbage collected.
	if err := reconciler.reconcileFlinkNativeConfigMaps(ctx); err != nil {
		return ctrl.Result{}, err
	}

	if IsApplicationModeCluster(cluster) {
		if workload := reconciler.observed.flinkJobSubmitter.workload(); workload != nil {
			if err := reconciler.deleteJobWorkload(ctx, workload); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else {
		if jm := reconciler.observed.jmStatefulSet; jm != nil {
			if err := reconciler.deleteComponent(ctx, jm, "JobManager StatefulSet"); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	podsRemaining, err := reconciler.jobManagerPodsRemaining(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if podsRemaining {
		log.Info("Waiting for JobManager pods to terminate before allowing cluster deletion to complete")
		return requeueResult, nil
	}

	patch := client.MergeFrom(cluster.DeepCopy())
	controllerutil.RemoveFinalizer(cluster, v1beta1.JobManagerShutdownFinalizer)
	if err := reconciler.k8sClient.Patch(ctx, cluster, patch); err != nil {
		log.Error(err, "Failed to remove JobManager shutdown finalizer")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (reconciler *ClusterReconciler) jobManagerPodsRemaining(ctx context.Context) (bool, error) {
	cluster := reconciler.observed.cluster
	var podList corev1.PodList
	if err := reconciler.k8sClient.List(
		ctx,
		&podList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{"cluster": cluster.Name, "component": "jobmanager"},
	); err != nil {
		return false, err
	}
	return len(podList.Items) > 0, nil
}

// ensureFinalizer adds the JobManager shutdown finalizer to HA-enabled clusters that don't
// already have it. It reports whether a write was actually issued.
func (reconciler *ClusterReconciler) ensureFinalizer(ctx context.Context) (bool, error) {
	cluster := reconciler.observed.cluster
	if cluster.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(cluster, v1beta1.JobManagerShutdownFinalizer) {
		return false, nil
	}
	updated := cluster.DeepCopy()
	controllerutil.AddFinalizer(updated, v1beta1.JobManagerShutdownFinalizer)
	if err := reconciler.k8sClient.Patch(ctx, updated, client.MergeFrom(cluster)); err != nil {
		return false, err
	}
	return true, nil
}

func (reconciler *ClusterReconciler) reconcileBatchScheduler() error {
	cluster := reconciler.observed.cluster
	schedulerSpec := cluster.Spec.BatchScheduler
	if schedulerSpec == nil || schedulerSpec.Name == "" {
		return nil
	}

	scheduler, err := batchscheduler.GetScheduler(schedulerSpec.Name)
	if err != nil {
		return err
	}

	options := schedulerTypes.SchedulerOptions{
		ClusterName:       cluster.Name,
		ClusterNamespace:  cluster.Namespace,
		Queue:             schedulerSpec.Queue,
		PriorityClassName: schedulerSpec.PriorityClassName,
		OwnerReferences:   []metav1.OwnerReference{ToOwnerReference(cluster)},
	}
	err = scheduler.Schedule(options, &reconciler.desired)
	if err != nil {
		return err
	}

	return nil
}

func (reconciler *ClusterReconciler) reconcileJobManagerStatefulSet(ctx context.Context) error {
	return reconciler.reconcileComponent(
		ctx,
		"JobManager",
		reconciler.desired.JmStatefulSet,
		reconciler.observed.jmStatefulSet)
}

func (reconciler *ClusterReconciler) reconcileTaskManagerStatefulSet(ctx context.Context) error {
	return reconciler.reconcileComponent(
		ctx,
		"TaskManager",
		reconciler.desired.TmStatefulSet,
		reconciler.observed.tmStatefulSet)
}

func (reconciler *ClusterReconciler) reconcileTaskManagerDeployment(ctx context.Context) error {
	return reconciler.reconcileComponent(
		ctx,
		"TaskManager",
		reconciler.desired.TmDeployment,
		reconciler.observed.tmDeployment)
}

func (reconciler *ClusterReconciler) reconcileComponent(
	ctx context.Context,
	component string,
	desiredObj client.Object,
	observedObj client.Object) error {
	log := logr.FromContextOrDiscard(ctx).WithValues("component", component)
	desiredObjIsNil := reflect.ValueOf(desiredObj).IsNil()
	observedObjIsNil := reflect.ValueOf(observedObj).IsNil()

	if !desiredObjIsNil && observedObjIsNil {
		return reconciler.createComponent(ctx, desiredObj, component)
	}

	if !desiredObjIsNil && !observedObjIsNil {
		var cluster = reconciler.observed.cluster
		if shouldUpdateCluster(&reconciler.observed) && !isComponentUpdated(observedObj, cluster) {
			var err error
			if shouldRecreateOnUpdate(&reconciler.observed) {
				err = reconciler.deleteComponent(ctx, desiredObj, component)
			} else {
				err = reconciler.updateComponent(ctx, desiredObj, component)
			}
			if err != nil {
				return err
			}
			return nil
		}
		log.Info("Component already exists, no action", "component", component)
		return nil
	}

	if desiredObjIsNil && !observedObjIsNil {
		return reconciler.deleteComponent(ctx, observedObj, component)
	}

	return nil
}

func (reconciler *ClusterReconciler) reconcileHorizontalPodAutoscaler(ctx context.Context) error {
	return reconciler.reconcileComponent(
		ctx,
		"HorizontalPodAutoscaler",
		reconciler.desired.HorizontalPodAutoscaler,
		reconciler.observed.horizontalPodAutoscaler)
}

func (reconciler *ClusterReconciler) reconcileTaskManagerService(ctx context.Context) error {
	var desiredTmService = reconciler.desired.TmService
	var observedTmService = reconciler.observed.tmService

	if desiredTmService != nil && observedTmService != nil {
		// v1.Service API does not handle update correctly when below values are empty.
		desiredTmService.SetResourceVersion(observedTmService.GetResourceVersion())
		desiredTmService.Spec.ClusterIP = observedTmService.Spec.ClusterIP
	}
	return reconciler.reconcileComponent(ctx, "TaskManagerService", desiredTmService, observedTmService)
}

func (reconciler *ClusterReconciler) createComponent(
	ctx context.Context, obj client.Object, component string) error {
	log := logr.FromContextOrDiscard(ctx).WithValues("component", component)

	if err := reconciler.k8sClient.Create(ctx, obj); err != nil {
		log.Error(err, "Failed to create", "object", logObjectSummary(obj))
		return err
	}

	log.Info("Created", "object", logObjectSummary(obj))
	return nil
}

func (reconciler *ClusterReconciler) updateComponent(ctx context.Context, desired client.Object, component string) error {
	log := logr.FromContextOrDiscard(ctx).WithValues("component", component)
	var k8sClient = reconciler.k8sClient

	if err := k8sClient.Update(ctx, desired); err != nil {
		log.Error(err, "Failed to update component for update", "object", logObjectSummary(desired))
		return err
	}

	log.Info("Updated", "object", logObjectSummary(desired))
	return nil
}

func (reconciler *ClusterReconciler) deleteComponent(
	ctx context.Context, obj client.Object, component string) error {
	log := logr.FromContextOrDiscard(ctx).WithValues("component", component)
	var k8sClient = reconciler.k8sClient

	if err := client.IgnoreNotFound(k8sClient.Delete(ctx, obj)); err != nil {
		log.Error(err, "Failed to delete", "object", logObjectSummary(obj))
		return err
	}

	log.Info("Deleted", "object", logObjectSummary(obj))
	return nil
}

func (reconciler *ClusterReconciler) reconcileJobManagerService(ctx context.Context) error {
	var desiredJmService = reconciler.desired.JmService
	var observedJmService = reconciler.observed.jmService

	if desiredJmService != nil && observedJmService != nil {
		// Check before copying ClusterIP so headless <-> ClusterIP transitions still recreate.
		sameServiceShape := observedJmService.Spec.Type == desiredJmService.Spec.Type &&
			(observedJmService.Spec.ClusterIP == corev1.ClusterIPNone) == (desiredJmService.Spec.ClusterIP == corev1.ClusterIPNone)

		// v1.Service API does not handle update correctly when below values are empty.
		desiredJmService.SetResourceVersion(observedJmService.GetResourceVersion())
		desiredJmService.Spec.ClusterIP = observedJmService.Spec.ClusterIP

		// Update in place instead of deleting on recreateOnUpdate so the ClusterIP stays stable
		// and fast-booting TaskManagers do not cache a deleted ClusterIP from DNS.
		if sameServiceShape &&
			shouldUpdateCluster(&reconciler.observed) &&
			!isComponentUpdated(observedJmService, reconciler.observed.cluster) {
			return reconciler.updateComponent(ctx, desiredJmService, "JobManagerService")
		}
	}

	return reconciler.reconcileComponent(ctx, "JobManagerService", desiredJmService, observedJmService)
}

func (reconciler *ClusterReconciler) reconcileJobManagerIngress(ctx context.Context) error {
	var desiredJmIngress = reconciler.desired.JmIngress
	var observedJmIngress = reconciler.observed.jmIngress

	return reconciler.reconcileComponent(ctx, "JobManagerIngress", desiredJmIngress, observedJmIngress)
}

func (reconciler *ClusterReconciler) reconcileConfigMap(ctx context.Context) error {
	var desiredConfigMap = reconciler.desired.ConfigMap
	var observedConfigMap = reconciler.observed.configMap

	return reconciler.reconcileComponent(ctx, "ConfigMap", desiredConfigMap, observedConfigMap)
}

// Set the owner reference of the cluster to the ConfigMaps (if they don't already have one)
func (reconciler *ClusterReconciler) reconcileFlinkNativeConfigMaps(ctx context.Context) error {
	observed := reconciler.observed.flinkNativeConfigMaps
	if observed == nil {
		return nil
	}
	for i := range observed.Items {
		cm := &observed.Items[i]
		if len(cm.OwnerReferences) == 0 {
			cm.OwnerReferences = []metav1.OwnerReference{ToOwnerReference(reconciler.observed.cluster)}
			if err := reconciler.updateComponent(ctx, cm, "Flink-native ConfigMap"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (reconciler *ClusterReconciler) reconcilePodDisruptionBudget(ctx context.Context) error {
	desiredPodDisruptionBudget := reconciler.desired.PodDisruptionBudget
	observedPodDisruptionBudget := reconciler.observed.podDisruptionBudget

	if desiredPodDisruptionBudget != nil && observedPodDisruptionBudget != nil {
		// When updating a PodDisruptionBudget, the resource version must be set!
		// Setting the resource version to the observed resource version ensures that the update is not rejected
		desiredPodDisruptionBudget.SetResourceVersion(observedPodDisruptionBudget.ResourceVersion)
	}

	return reconciler.reconcileComponent(
		ctx,
		"PodDisruptionBudget",
		desiredPodDisruptionBudget,
		observedPodDisruptionBudget)

}

func (reconciler *ClusterReconciler) reconcilePersistentVolumeClaims(ctx context.Context) error {
	observed := reconciler.observed
	pvcs := observed.persistentVolumeClaims
	jm := observed.jmStatefulSet
	tm := observed.tmStatefulSet

	for _, pvc := range pvcs.Items {
		if c, ok := pvc.Labels["component"]; ok && c == "jobmanager" && jm != nil {
			reconciler.reconcilePersistentVolumeClaim(ctx, &pvc, jm)
		}
		if c, ok := pvc.Labels["component"]; ok && c == "taskmanager" && tm != nil {
			reconciler.reconcilePersistentVolumeClaim(ctx, &pvc, tm)
		}
	}

	return nil
}

func (reconciler *ClusterReconciler) reconcilePersistentVolumeClaim(ctx context.Context, pvc *corev1.PersistentVolumeClaim, sset *appsv1.StatefulSet) error {
	log := logr.FromContextOrDiscard(ctx)
	k8sClient := reconciler.k8sClient

	for _, ownerRef := range pvc.GetOwnerReferences() {
		if ownerRef.Kind == sset.Kind {
			return nil
		}
	}

	patch := fmt.Sprintf(
		`{"metadata":{"ownerReferences":[{"apiVersion":"%s","kind":"%s","name":"%s","uid":"%s","controller":true,"blockOwnerDeletion":false}],"uid":"%s"}}`,
		sset.APIVersion,
		sset.Kind,
		sset.GetName(),
		sset.GetUID(),
		pvc.GetUID(),
	)
	err := k8sClient.Patch(ctx, pvc, client.RawPatch(types.MergePatchType, []byte(patch)))
	if err != nil {
		log.Error(err, "Failed to update PersistentVolumeClaim")
	} else {
		log.Info("PersistentVolumeClaim patched")
	}

	return err
}

func (reconciler *ClusterReconciler) reconcileJob(ctx context.Context) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)
	var desiredJob = getDesiredJobWorkload(&reconciler.desired)
	var observed = reconciler.observed
	var recorded = observed.cluster.Status
	var jobSpec = observed.cluster.Spec.Job
	var job = recorded.Components.Job
	var err error
	var jobID = reconciler.getFlinkJobID()

	// Update status changed via job reconciliation.
	var newSavepointStatus *v1beta1.SavepointStatus
	var newControlStatus *v1beta1.FlinkClusterControlStatus
	defer reconciler.updateStatus(ctx, &newSavepointStatus, &newControlStatus)

	observedSubmitter := observed.flinkJobSubmitter.workload()

	if desiredJob != nil && job.IsTerminated(&observed.cluster.Spec) {
		// When the job was stopped as part of an update (savepoint trigger
		// reason is "update"), don't treat it as terminally done. Flink reports
		// a job stopped through /stop as FINISHED, which maps to Succeeded.
		// The operator needs to proceed with creating a new job submitter to
		// restart the job from the savepoint taken during the update.
		// Stop-with-savepoint normally produces Succeeded. Accept Cancelled as well
		// for updates started by older operator versions and unexpected cancellation
		// after the final update savepoint completed.
		savepointStatus := recorded.Savepoint
		stoppedForUpdate := job.FinalSavepoint &&
			(job.State == v1beta1.JobStateCancelled ||
				job.State == v1beta1.JobStateSucceeded) &&
			savepointStatus != nil &&
			savepointStatus.TriggerReason == v1beta1.SavepointReasonUpdate
		if !stoppedForUpdate {
			if err := reconciler.scaleJobManagerDeployment(ctx); err != nil {
				return requeueResult, err
			}
			// Check again whether the lost job recovered before its recovery timeout.
			if isLostJobRecoverable(&observed) {
				return requeueResult, nil
			}
			return ctrl.Result{}, nil
		}
		log.Info("Job was stopped for update, proceeding with job resubmission")
	}

	if wasJobCancelRequested(observed.cluster.Status.Control) {
		log.Info("Force tearing down the job")
		userControl := getNewControlRequest(observed.cluster)
		if userControl == v1beta1.ControlNameJobCancel {
			newControlStatus = getControlStatus(userControl, v1beta1.ControlStateInProgress)
		}
		// cancel all running jobs
		if job.IsActive() {
			if err := reconciler.cancelRunningJobs(ctx, true /* takeSavepoint */); err != nil && !errors.IsResourceExpired(err) {
				return requeueResult, err
			}
		}
		// kill job submitter pod
		if observedSubmitter != nil {
			if err := reconciler.deleteJobWorkload(ctx, observedSubmitter); err != nil {
				return requeueResult, err
			}
		}
	}

	// Create new Flink job submitter when starting new job, updating job or restarting job in failure.
	if desiredJob != nil && !job.IsActive() {
		log.Info("Deploying Flink job")

		// TODO: Record event or introduce Condition in CRD status to notify update state pended.
		// https://github.com/kubernetes/apimachinery/blob/57f2a0733447cfd41294477d833cce6580faaca3/pkg/apis/meta/v1/types.go#L1376
		var unexpectedJobs = observed.flinkJob.unexpected
		if len(unexpectedJobs) > 0 {
			// This is an exceptional situation.
			// There should be no jobs because all jobs are terminated in the previous iterations.
			// In this case user should identify the problem so that the job is not executed multiple times unintentionally
			// cause of Flink error, Flink operator error or other unknown error.
			// If user want to proceed, unexpected jobs should be terminated.
			log.Error(errors.NewInternalError(fmt.Errorf("unexpected jobs found")), "Failed to create job submitter", "unexpected jobs", unexpectedJobs)
			return ctrl.Result{}, nil
		}

		// Deployment or Job deletion can complete before its pods terminate. Do not start
		// the replacement with the same job ID while the old JobManager is alive.
		if IsApplicationModeCluster(observed.cluster) && observedSubmitter == nil && getDesiredJobWorkload(&reconciler.desired) != nil {
			podsRemaining, err := reconciler.jobManagerPodsRemaining(ctx)
			if err != nil {
				return requeueResult, err
			}
			if podsRemaining {
				log.Info("Waiting for JobManager pods to terminate before creating replacement JobManager")
				return requeueResult, nil
			}
			if shouldDeleteHighAvailabilityConfigMaps(&observed) {
				if err := reconciler.deleteHighAvailabilityConfigMaps(ctx); err != nil {
					log.Error(err, "Failed to delete high availability ConfigMaps")
					return requeueResult, err
				}
			}
		}

		// Create Flink job submitter
		log.Info("Updating job status to proceed creating new job submitter")
		// Job status must be updated before creating a job submitter to ensure the observed job is the job submitted by the operator.
		err = reconciler.updateJobDeployStatus(ctx)
		if err != nil {
			log.Info("Failed to update the job status for job submission")
			return requeueResult, err
		}

		if observedSubmitter != nil {
			var shouldDeleteForRestart bool
			if !recorded.Revision.IsUpdateTriggered() && recorded.Revision.CurrentRevision != "" {
				shouldDeleteForRestart = observedSubmitter.GetLabels()[RevisionNameLabel] ==
					getCurrentRevisionName(&recorded.Revision)
			}
			if !isComponentUpdated(observedSubmitter, observed.cluster) || shouldDeleteForRestart {
				log.Info("Found old job submitter")
				err = reconciler.deleteJobWorkload(ctx, observedSubmitter)
				if err != nil {
					return requeueResult, err
				}
			} else if isJobWorkloadFailed(observedSubmitter) {
				log.Info("Found failed job submitter")
				err = reconciler.deleteJobWorkload(ctx, observedSubmitter)
				if err != nil {
					return requeueResult, err
				}
			} else {
				log.Info("Found job submitter, wait for it to be active or failed")
				return requeueResult, nil
			}
		} else {
			err = reconciler.createJobWorkload(ctx, desiredJob)
		}

		return requeueResult, err
	}

	if desiredJob != nil && job.IsActive() {
		if job.State == v1beta1.JobStateDeploying {
			log.Info("Job submitter is deployed, wait until completed")
			return requeueResult, nil
		}

		// Suspend or stop job to proceed update.
		if recorded.Revision.IsUpdateTriggered() && !isScaleUpdate(observed.revisions, observed.cluster) {
			log.Info("Preparing job update")
			var takeSavepoint = jobSpec.TakeSavepointOnUpdate == nil || *jobSpec.TakeSavepointOnUpdate
			var shouldSuspend = takeSavepoint && util.IsBlank(jobSpec.FromSavepoint)
			var savepointStatus = recorded.Savepoint
			if shouldSuspend {
				newSavepointStatus, err = reconciler.trySuspendJob(ctx)
				if newSavepointStatus != nil {
					savepointStatus = newSavepointStatus
				}
			} else if shouldUpdateJob(&observed) {
				err = reconciler.cancelJob(ctx)
			}
			return ctrl.Result{
				Requeue:      true,
				RequeueAfter: getUpdateSavepointRequeueInterval(savepointStatus, time.Now()),
			}, err
		}

		// Trigger savepoint if required.
		if len(jobID) > 0 {
			var savepointReason = reconciler.shouldTakeSavepoint()
			// When savepointReason is "job-cancel", the job has already been canceled in cancelRunningJobs.
			if savepointReason != "" && savepointReason != v1beta1.SavepointReasonJobCancel {
				newSavepointStatus, err = reconciler.triggerSavepoint(ctx, jobID, savepointReason, false)
			}
			// Get new control status when the savepoint reason matches the requested control.
			var userControl = getNewControlRequest(observed.cluster)
			if userControl == v1beta1.ControlNameSavepoint && savepointReason == v1beta1.SavepointReasonUserRequested {
				newControlStatus = getControlStatus(userControl, v1beta1.ControlStateInProgress)
			}
			return requeueResult, err
		}

		log.Info("Job is not finished yet, no action", "jobID", jobID)
		return requeueResult, nil
	}

	// Job finished. Stop Flink job and kill job-submitter.
	if desiredJob == nil && (!job.IsStopped() || observedSubmitter != nil) {
		if job.IsActive() {
			userControl := getNewControlRequest(observed.cluster)
			if userControl == v1beta1.ControlNameJobCancel {
				newControlStatus = getControlStatus(userControl, v1beta1.ControlStateInProgress)
			}

			log.Info("Stopping job", "jobID", jobID)
			if err := reconciler.cancelRunningJobs(ctx, true /* takeSavepoint */); err != nil {
				return requeueResult, err
			}
		} else if job.IsStopped() && observedSubmitter != nil {
			if observed.cluster.Status.Components.Job.SubmitterExitCode == -1 {
				log.Info("Job submitter has not finished yet")
				return requeueResult, err
			}
			if err := reconciler.deleteJobWorkload(ctx, observedSubmitter); err != nil {
				return requeueResult, err
			}
		}

		// to make sure the job is stopped
		return requeueResult, nil
	}

	if job.IsStopped() {
		log.Info("Job has finished, no action")
	}

	return ctrl.Result{}, nil
}

// shouldDeleteHighAvailabilityConfigMaps returns true when the JobManager Deployment of a new revision
// is about to be created. The HA metadata of its predecessor would make it resume the previous job
// instead of starting the updated one from the update savepoint. A JobManager Deployment recreated
// outside of an update keeps the metadata to recover its job.
func shouldDeleteHighAvailabilityConfigMaps(observed *ObservedClusterState) bool {
	var cluster = observed.cluster
	return IsApplicationModeCluster(cluster) &&
		isJobManagerDeployment(cluster) &&
		cluster.IsHighAvailabilityEnabled() &&
		shouldUpdateJob(observed)
}

// deleteHighAvailabilityConfigMaps deletes the HA ConfigMaps Flink created for the cluster:
// "<cluster-id>-cluster-config-map" and the per-job "<cluster-id>-<job-id>-config-map".
func (reconciler *ClusterReconciler) deleteHighAvailabilityConfigMaps(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	var cluster = reconciler.observed.cluster
	var clusterID = cluster.GetKubernetesClusterID()
	var observed = reconciler.observed.flinkNativeConfigMaps
	if clusterID == "" || observed == nil {
		return nil
	}

	var deleted []string
	for i := range observed.Items {
		var configMap = &observed.Items[i]
		if !isHighAvailabilityConfigMapName(cluster, configMap.Name) {
			continue
		}
		var uid = configMap.UID
		err := reconciler.k8sClient.Delete(ctx, configMap, client.Preconditions{UID: &uid})
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		deleted = append(deleted, configMap.Name)
	}
	if len(deleted) > 0 {
		log.Info("Deleted high availability ConfigMaps before creating the JobManager of the new revision", "names", deleted)
	}
	return nil
}

var flinkJobIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func isHighAvailabilityConfigMapName(cluster *v1beta1.FlinkCluster, name string) bool {
	if name == cluster.GetHAConfigMapName() {
		return true
	}
	jobID, ok := strings.CutPrefix(name, cluster.GetKubernetesClusterID()+"-")
	if !ok {
		return false
	}
	jobID, ok = strings.CutSuffix(jobID, "-config-map")
	return ok && flinkJobIDPattern.MatchString(jobID)
}

// getDesiredJobWorkload returns the desired workload that runs the job: the JobManager Deployment,
// the JobManager Job in application mode or the job submitter Job. It returns nil if there is none.
func getDesiredJobWorkload(desired *model.DesiredClusterState) client.Object {
	switch {
	case desired.JmDeployment != nil:
		return desired.JmDeployment
	case desired.Job != nil:
		return desired.Job
	}
	return nil
}

// isJobWorkloadFailed returns true if the Job running the job failed. A JobManager Deployment
// restarts its pod instead of failing.
func isJobWorkloadFailed(workload client.Object) bool {
	job, ok := workload.(*batchv1.Job)
	return ok && job.Status.Failed >= 1
}

// getJobWorkloadName returns the name of the workload kind for logs.
func getJobWorkloadName(workload client.Object) string {
	if _, ok := workload.(*appsv1.Deployment); ok {
		return "JobManager Deployment"
	}
	return "job submitter"
}

func (reconciler *ClusterReconciler) createJobWorkload(ctx context.Context, job client.Object) error {
	log := logr.FromContextOrDiscard(ctx)
	var k8sClient = reconciler.k8sClient
	var workloadName = getJobWorkloadName(job)

	log.Info("Creating "+workloadName, "job", logObjectSummary(job))
	var err = k8sClient.Create(ctx, job)
	if err != nil {
		log.Info("Failed to create "+workloadName, "error", err)
	} else {
		log.Info(workloadName + " created")
	}

	return err
}

// scaleJobManagerDeployment sets the replicas of the observed JobManager Deployment to the desired ones,
// which removes its pod once the job is terminated.
func (reconciler *ClusterReconciler) scaleJobManagerDeployment(ctx context.Context) error {
	var desired = reconciler.desired.JmDeployment
	var observed = reconciler.observed.flinkJobSubmitter.deployment
	if desired == nil || observed == nil || reflect.DeepEqual(desired.Spec.Replicas, observed.Spec.Replicas) {
		return nil
	}

	log := logr.FromContextOrDiscard(ctx)
	log.Info("Scaling JobManager Deployment", "replicas", *desired.Spec.Replicas)
	var scaled = observed.DeepCopy()
	scaled.Spec.Replicas = desired.Spec.Replicas
	var err = reconciler.k8sClient.Patch(ctx, scaled, client.MergeFrom(observed))
	if err != nil {
		log.Error(err, "Failed to scale JobManager Deployment")
	}
	return err
}

func (reconciler *ClusterReconciler) deleteJobWorkload(ctx context.Context, job client.Object) error {
	log := logr.FromContextOrDiscard(ctx)
	var k8sClient = reconciler.k8sClient

	var deletePolicy = metav1.DeletePropagationBackground
	var deleteOption = client.DeleteOptions{PropagationPolicy: &deletePolicy}

	var workloadName = getJobWorkloadName(job)
	log.Info("Deleting "+workloadName, "job", logObjectSummary(job))
	var err = k8sClient.Delete(ctx, job, &deleteOption)
	err = client.IgnoreNotFound(err)
	if err != nil {
		log.Error(err, "Failed to delete "+workloadName)
	} else {
		log.Info(workloadName + " deleted")
	}
	return err
}

func (reconciler *ClusterReconciler) getFlinkJobID() string {
	var jobStatus = reconciler.observed.cluster.Status.Components.Job
	if jobStatus != nil && len(jobStatus.ID) > 0 {
		return jobStatus.ID
	}
	return ""
}

func (reconciler *ClusterReconciler) trySuspendJob(ctx context.Context) (*v1beta1.SavepointStatus, error) {
	log := logr.FromContextOrDiscard(ctx)
	var recorded = reconciler.observed.cluster.Status

	if !canTakeSavepoint(reconciler.observed.cluster) {
		return nil, nil
	}

	var jobID = reconciler.getFlinkJobID()

	log.Info("Checking the conditions for progressing")
	var canSuspend = reconciler.canSuspendJob(ctx, jobID, recorded.Savepoint)
	if canSuspend {
		log.Info("Stopping job with savepoint for update")
		var newSavepointStatus, err = reconciler.triggerSavepoint(ctx, jobID, v1beta1.SavepointReasonUpdate, true)
		if err != nil {
			log.Info("Failed to stop job with savepoint", "jobID", jobID, "triggerID", newSavepointStatus.TriggerID, "error", err)
		} else {
			log.Info("Successfully triggered stop with savepoint", "jobID", jobID, "triggerID", newSavepointStatus.TriggerID)
		}
		return newSavepointStatus, err
	}

	return nil, nil
}

func (reconciler *ClusterReconciler) cancelJob(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	var observedFlinkJob = reconciler.observed.flinkJob.status

	log.Info("Stopping Flink job", "job", logFlinkJobSummary(observedFlinkJob))
	var err = reconciler.cancelRunningJobs(ctx, false /* takeSavepoint */)
	if err != nil {
		log.Info("Failed to stop Flink job")
		return err
	}

	// TODO: Not to delete the job submitter immediately, and retain the latest ones for inspection.
	var observedSubmitter = reconciler.observed.flinkJobSubmitter.workload()
	if observedSubmitter != nil {
		var err = reconciler.deleteJobWorkload(ctx, observedSubmitter)
		if err != nil {
			log.Error(
				err, "Failed to delete job submitter", "job", observedSubmitter)
			return err
		}
	}

	return nil
}

// Cancel running jobs.
func (reconciler *ClusterReconciler) cancelRunningJobs(
	ctx context.Context,
	takeSavepoint bool) error {
	var runningJobs = reconciler.observed.flinkJob.unexpected
	var flinkJob = reconciler.observed.flinkJob.status
	if flinkJob != nil && flinkJob.Id != "" &&
		getFlinkJobDeploymentState(flinkJob.State) == v1beta1.JobStateRunning {
		runningJobs = append(runningJobs, flinkJob.Id)
	}
	if len(runningJobs) == 0 {
		return errors.NewResourceExpired("no running Flink jobs to stop")
	}
	return reconciler.cancelJobs(ctx, takeSavepoint, runningJobs)
}

// Cancel jobs.
func (reconciler *ClusterReconciler) cancelJobs(
	ctx context.Context,
	takeSavepoint bool,
	jobs []string) error {
	log := logr.FromContextOrDiscard(ctx)
	for _, jobID := range jobs {
		log.Info("Cancel running job", "jobID", jobID)
		var err = reconciler.cancelFlinkJob(ctx, jobID, takeSavepoint)
		if err != nil {
			log.Error(err, "Failed to cancel running job", "jobID", jobID)
			return err
		}
	}
	return nil
}

// Stops a Flink job. If takeSavepoint is true and savepoints are configured, uses the /stop
// endpoint to atomically create a savepoint and stop the job. Otherwise, cancels the job
// immediately without a savepoint.
func (reconciler *ClusterReconciler) cancelFlinkJob(ctx context.Context, jobID string, takeSavepoint bool) error {
	log := logr.FromContextOrDiscard(ctx)
	var apiBaseURL = getFlinkAPIBaseURL(reconciler.observed.cluster)

	if takeSavepoint && canTakeSavepoint(reconciler.observed.cluster) {
		log.Info("Stopping job with savepoint", "jobID", jobID)
		newSavepointStatus, err := reconciler.triggerSavepoint(ctx, jobID, v1beta1.SavepointReasonJobCancel, true)
		if err != nil {
			return err
		}
		var newControlStatus *v1beta1.FlinkClusterControlStatus
		reconciler.updateStatus(ctx, &newSavepointStatus, &newControlStatus)
		location, err := reconciler.waitForSavepointCompleted(ctx, apiBaseURL, jobID, newSavepointStatus.TriggerID)
		reconciler.updateFinalSavepointStatus(ctx, newSavepointStatus, location, err)
		return err
	}

	log.Info("Cancelling job", "jobID", jobID)
	return reconciler.flinkClient.StopJob(apiBaseURL, jobID)
}

// waitForSavepointCompleted polls the savepoint status until it succeeds, fails, or times out.
// On success, it returns the savepoint location.
func (reconciler *ClusterReconciler) waitForSavepointCompleted(ctx context.Context, apiBaseURL string, jobID string, triggerID string) (string, error) {
	log := logr.FromContextOrDiscard(ctx)
	log.Info("Polling savepoint status", "jobID", jobID, "triggerID", triggerID)
	var delay = 100 * time.Millisecond
	const maxDelay = 5 * time.Second
	const backoffMultiplier = 2

	// Extract savepoint timeout from job configuration.
	maxWait := 10 * time.Minute
	if props := reconciler.observed.cluster.Spec.FlinkProperties; props != nil {
		if v, ok := props["execution.checkpointing.timeout"]; ok {
			if d, err := parseFlinkDuration(v); err == nil {
				maxWait = d
			}
		}
	}

	// When using stop-with-savepoint, it may appear that a race condition could occur between
	// the JobManager shutting down after the savepoint completes and the client polling for the
	// savepoint status. This is not the case - the JobManager deliberately delays its shutdown
	// until the result has been queried. Flink maintains a cache (CompletedOperationCache)
	// for asynchronous results for this purpose, configurable via the rest.async.store-duration
	// timeout setting (5 minutes).
	deadline := time.Now().Add(maxWait)
	for {
		time.Sleep(delay)
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timed out stopping job %s with savepoint, please configure a larger timeout via 'execution.checkpointing.timeout'", jobID)
		}
		status, err := reconciler.flinkClient.GetSavepointStatus(apiBaseURL, jobID, triggerID)
		if err != nil {
			return "", fmt.Errorf("failed to get savepoint status for job %s: %w", jobID, err)
		}
		if status.IsFailed() {
			return "", fmt.Errorf("savepoint failed for job %s: %s", jobID, status.FailureCause.StackTrace)
		}
		if status.IsSuccessful() {
			log.Info("Savepoint completed", "jobID", jobID, "location", status.Location)
			return status.Location, nil
		}
		delay = time.Duration(float64(delay) * backoffMultiplier)
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// canSuspendJob reports whether a new stop-with-savepoint request should be triggered.
func (reconciler *ClusterReconciler) canSuspendJob(ctx context.Context, jobID string, s *v1beta1.SavepointStatus) bool {
	log := logr.FromContextOrDiscard(ctx)
	var firstTry = !finalSavepointRequested(jobID, s)
	if firstTry {
		return true
	}

	switch s.State {
	case v1beta1.SavepointStateSucceeded:
		job := reconciler.observed.cluster.Status.Components.Job
		if job != nil && !job.FinalSavepoint {
			log.Info("Previous update savepoint does not belong to the current job execution")
			return true
		}
		log.Info("Successfully savepoint completed, wait until the job stops")
		return false
	case v1beta1.SavepointStateInProgress:
		log.Info("Savepoint is in progress, wait until it is completed")
		return false
	case v1beta1.SavepointStateTriggerFailed:
		log.Info("Savepoint trigger failed in previous request")
	case v1beta1.SavepointStateFailed:
		log.Info("Savepoint failed on previous request")
	}

	var retryTimeArrived = hasTimeElapsed(s.UpdateTime, time.Now(), SavepointRetryIntervalSeconds)
	if !retryTimeArrived {
		log.Info("Wait until next retry time arrived")
	}
	return retryTimeArrived
}

func (reconciler *ClusterReconciler) shouldTakeSavepoint() v1beta1.SavepointReason {
	var observed = reconciler.observed
	var cluster = observed.cluster
	var jobSpec = observed.cluster.Spec.Job
	var job = observed.cluster.Status.Components.Job
	var savepoint = observed.cluster.Status.Savepoint
	var newRequestedControl = getNewControlRequest(cluster)

	if !canTakeSavepoint(reconciler.observed.cluster) {
		return ""
	}

	// Savepoint trigger priority is user request including update and job stop.
	switch {
	// TODO: spec.job.cancelRequested will be deprecated
	// Should stop job with savepoint by user requested control
	case newRequestedControl == v1beta1.ControlNameJobCancel || (jobSpec.CancelRequested != nil && *jobSpec.CancelRequested):
		return v1beta1.SavepointReasonJobCancel
	// Take savepoint by user request
	case newRequestedControl == v1beta1.ControlNameSavepoint:
		fallthrough
	// TODO: spec.job.savepointGeneration will be deprecated
	case jobSpec.SavepointGeneration > job.SavepointGeneration:
		// Triggered by savepointGeneration increased.
		// When previous savepoint is failed, savepoint trigger by spec.job.savepointGeneration is not possible
		// because the field cannot be increased more.
		// Note: checkSavepointGeneration in flinkcluster_validate.go
		return v1beta1.SavepointReasonUserRequested
	// Scheduled auto savepoint
	case jobSpec.AutoSavepointSeconds != nil:
		// When previous try was failed, check retry interval.
		if savepoint.IsFailed() && savepoint.TriggerReason == v1beta1.SavepointReasonScheduled {
			var nextRetryTime = util.GetTime(savepoint.UpdateTime).Add(SavepointRetryIntervalSeconds * time.Second)
			if time.Now().After(nextRetryTime) {
				return v1beta1.SavepointReasonScheduled
			} else {
				return ""
			}
		}
		// Check if next trigger time arrived.
		var compareTime string
		if len(job.SavepointTime) == 0 {
			compareTime = job.StartTime
		} else {
			compareTime = job.SavepointTime
		}
		var nextTime = getTimeAfterAddedSeconds(compareTime, int64(*jobSpec.AutoSavepointSeconds))
		if time.Now().After(nextTime) {
			return v1beta1.SavepointReasonScheduled
		}
	}
	return ""
}

// Trigger a savepoint for a job, using /stop when stop is true, then return
// the savepoint status to update.
func (reconciler *ClusterReconciler) triggerSavepoint(
	ctx context.Context,
	jobID string,
	triggerReason v1beta1.SavepointReason,
	stop bool) (*v1beta1.SavepointStatus, error) {
	log := logr.FromContextOrDiscard(ctx)
	var cluster = reconciler.observed.cluster
	var apiBaseURL = getFlinkAPIBaseURL(reconciler.observed.cluster)
	var triggerSuccess bool
	var savepointTriggerID *flink.SavepointTriggerID
	var triggerID string
	var message string
	var formatType = savepointFormatType(cluster)
	var err error
	log.Info(fmt.Sprintf("Trigger savepoint for %s", triggerReason), "jobID", jobID)
	if stop {
		savepointTriggerID, err = reconciler.flinkClient.StopJobWithSavepoint(
			apiBaseURL, jobID, *cluster.Spec.Job.SavepointsDir, string(formatType))
	} else {
		savepointTriggerID, err = reconciler.flinkClient.TriggerSavepoint(
			apiBaseURL, jobID, *cluster.Spec.Job.SavepointsDir, false, string(formatType))
	}
	if err != nil {
		// limit message size to 1KiB
		if message = err.Error(); len(message) > 1024 {
			message = message[:1024] + "..."
		}
		triggerSuccess = false
		log.Info("Failed to trigger savepoint", "jobID", jobID, "triggerID", triggerID, "error", err)
	} else {
		triggerSuccess = true
		triggerID = savepointTriggerID.RequestID
		log.Info("Successfully savepoint triggered", "jobID", jobID, "triggerID", triggerID)
	}
	newSavepointStatus := reconciler.getNewSavepointStatus(triggerID, triggerReason, message, triggerSuccess, formatType)

	return newSavepointStatus, err
}

// savepointFormatType returns the format type to pass to the Flink REST API,
// or empty for Flink < 1.15 which does not support the formatType parameter.
func savepointFormatType(cluster *v1beta1.FlinkCluster) v1beta1.SavepointFormatType {
	appVersion, _ := version.NewVersion(cluster.Spec.FlinkVersion)
	if appVersion == nil || appVersion.LessThan(v115) {
		return ""
	}
	if cluster.Spec.Job == nil || cluster.Spec.Job.SavepointFormatType == nil {
		return ""
	}
	return *cluster.Spec.Job.SavepointFormatType
}

func (reconciler *ClusterReconciler) updateStatus(
	ctx context.Context, ss **v1beta1.SavepointStatus, cs **v1beta1.FlinkClusterControlStatus) {
	reconciler.updateStatusWithJob(ctx, ss, cs, nil)
}

// updateStatusWithJob behaves like updateStatus, and additionally applies jobUpdate to the
// recorded job status as part of the same status update, when jobUpdate is non-nil and a job
// is recorded.
func (reconciler *ClusterReconciler) updateStatusWithJob(
	ctx context.Context, ss **v1beta1.SavepointStatus, cs **v1beta1.FlinkClusterControlStatus, jobUpdate func(*v1beta1.JobStatus)) {
	log := logr.FromContextOrDiscard(ctx)

	var savepointStatus = *ss
	var controlStatus = *cs

	if savepointStatus == nil && controlStatus == nil && jobUpdate == nil {
		return
	}

	// Record events
	if savepointStatus != nil {
		eventType, eventReason, eventMessage := getSavepointEvent(*savepointStatus)
		reconciler.recorder.Event(reconciler.observed.cluster, eventType, eventReason, eventMessage)
	}
	if controlStatus != nil {
		eventType, eventReason, eventMessage := getControlEvent(*controlStatus)
		reconciler.recorder.Event(reconciler.observed.cluster, eventType, eventReason, eventMessage)
	}

	// Update status
	var clusterClone = reconciler.observed.cluster.DeepCopy()
	var statusUpdateErr error
	retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var newStatus = &clusterClone.Status
		if savepointStatus != nil {
			newStatus.Savepoint = savepointStatus
		}
		if controlStatus != nil {
			newStatus.Control = controlStatus
		}
		if jobUpdate != nil && newStatus.Components.Job != nil {
			jobUpdate(newStatus.Components.Job)
		}
		util.SetTimestamp(&newStatus.LastUpdateTime)
		log.Info(
			"Updating cluster status",
			"cluster", v1beta1.FlinkClusterLogSummary(clusterClone),
			"newStatus", logClusterStatusSummary(newStatus))
		statusUpdateErr = reconciler.k8sClient.Status().Update(ctx, clusterClone)
		if statusUpdateErr == nil {
			return nil
		}
		var clusterUpdated v1beta1.FlinkCluster
		if err := reconciler.k8sClient.Get(
			ctx,
			types.NamespacedName{Namespace: clusterClone.Namespace, Name: clusterClone.Name}, &clusterUpdated); err == nil {
			clusterClone = clusterUpdated.DeepCopy()
		}
		return statusUpdateErr
	})
	if statusUpdateErr != nil {
		log.Error(
			statusUpdateErr, "Failed to update status.", "error", statusUpdateErr)
	}
}

func (reconciler *ClusterReconciler) updateJobDeployStatus(ctx context.Context) error {
	var log = logr.FromContextOrDiscard(ctx)
	var observedCluster = reconciler.observed.cluster
	var desiredJobSubmitter = getDesiredJobWorkload(&reconciler.desired)
	var newJob *v1beta1.JobStatus
	var key = types.NamespacedName{Namespace: observedCluster.Namespace, Name: observedCluster.Name}

	var err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cluster v1beta1.FlinkCluster
		if getErr := reconciler.k8sClient.Get(ctx, key, &cluster); getErr != nil {
			return getErr
		}

		newJob = cluster.Status.Components.Job

		// Reset running job information.
		// newJob.ID = ""
		newJob.StartTime = ""
		newJob.CompletionTime = nil

		// Mark as job submitter is deployed.
		util.SetTimestamp(&newJob.DeployTime)
		util.SetTimestamp(&cluster.Status.LastUpdateTime)

		// Latest savepoint location should be fromSavepoint.
		var fromSavepoint = getFromSavepoint(getPodTemplate(desiredJobSubmitter).Spec)
		newJob.FromSavepoint = fromSavepoint
		if newJob.SavepointLocation != "" {
			newJob.SavepointLocation = fromSavepoint
		}

		return reconciler.k8sClient.Status().Update(ctx, &cluster)
	})
	if err != nil {
		log.Error(
			err, "Failed to update job status for new job submitter", "error", err)
	} else {
		log.Info("Succeeded to update job status for new job submitter.", "job status", newJob)
	}
	return err
}

// getNewSavepointStatus returns newly triggered savepoint status.
func (reconciler *ClusterReconciler) getNewSavepointStatus(triggerID string, triggerReason v1beta1.SavepointReason, message string, triggerSuccess bool, formatType v1beta1.SavepointFormatType) *v1beta1.SavepointStatus {
	var jobID = reconciler.getFlinkJobID()
	var savepointState string
	var now string
	util.SetTimestamp(&now)

	if triggerSuccess {
		savepointState = v1beta1.SavepointStateInProgress
	} else {
		savepointState = v1beta1.SavepointStateTriggerFailed
	}
	var savepointStatus = &v1beta1.SavepointStatus{
		JobID:         jobID,
		TriggerID:     triggerID,
		TriggerReason: triggerReason,
		TriggerTime:   now,
		UpdateTime:    now,
		Message:       message,
		State:         savepointState,
		FormatType:    formatType,
	}
	return savepointStatus
}

func (reconciler *ClusterReconciler) updateFinalSavepointStatus(ctx context.Context, inProgress *v1beta1.SavepointStatus, location string, savepointErr error) {
	finalStatus := inProgress.DeepCopy()
	util.SetTimestamp(&finalStatus.UpdateTime)
	if savepointErr != nil {
		finalStatus.State = v1beta1.SavepointStateFailed
		if msg := savepointErr.Error(); len(msg) > 1024 {
			finalStatus.Message = msg[:1024]
		} else {
			finalStatus.Message = msg
		}
	} else {
		finalStatus.State = v1beta1.SavepointStateSucceeded
	}
	var nilCS *v1beta1.FlinkClusterControlStatus
	var jobUpdate func(*v1beta1.JobStatus)
	if savepointErr == nil {
		jobUpdate = func(job *v1beta1.JobStatus) {
			job.SavepointGeneration++
			job.SavepointLocation = location
			job.FinalSavepoint = true
			util.SetTimestamp(&job.SavepointTime)
		}
	}
	reconciler.updateStatusWithJob(ctx, &finalStatus, &nilCS, jobUpdate)
}

// Convert raw time to object and add `addedSeconds` to it,
// getting a time object for the parsed `rawTime` with `addedSeconds` added to it.
func getTimeAfterAddedSeconds(rawTime string, addedSeconds int64) time.Time {
	var tc = &util.TimeConverter{}
	var lastTriggerTime = time.Time{}
	if len(rawTime) != 0 {
		lastTriggerTime = tc.FromString(rawTime)
	}
	return lastTriggerTime.Add(time.Duration(addedSeconds * int64(time.Second)))
}

func getUpdateSavepointRequeueInterval(savepoint *v1beta1.SavepointStatus, now time.Time) time.Duration {
	if isUpdateSavepointInProgress(savepoint) {
		triggerTime, err := time.Parse(time.RFC3339, savepoint.TriggerTime)
		if err == nil && !triggerTime.After(now) {
			triggerAge := now.Sub(triggerTime)
			switch {
			case triggerAge <= 4*time.Second:
				return time.Second
			case triggerAge <= 10*time.Second:
				return 2 * time.Second
			case triggerAge <= 30*time.Second:
				return 5 * time.Second
			default:
				return 10 * time.Second
			}
		}
	}

	return JobCheckInterval
}

func isUpdateSavepointInProgress(savepoint *v1beta1.SavepointStatus) bool {
	return savepoint != nil &&
		savepoint.TriggerReason == v1beta1.SavepointReasonUpdate &&
		savepoint.State == v1beta1.SavepointStateInProgress
}
