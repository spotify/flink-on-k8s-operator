package flinkcluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	v1beta1 "github.com/spotify/flink-on-k8s-operator/apis/flinkcluster/v1beta1"
	"github.com/spotify/flink-on-k8s-operator/internal/flink"
	"github.com/spotify/flink-on-k8s-operator/internal/model"
	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestUpdateJobDeployStatusRetriesConflict(t *testing.T) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))

	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{
					State:             v1beta1.JobStateUpdating,
					StartTime:         "2026-07-08T14:00:00Z",
					SavepointLocation: "gs://bucket/old-savepoint",
				},
			},
		},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		Build()

	var updateCalls atomic.Int32
	var interceptedClient = interceptor.NewClient(fakeClient, interceptor.Funcs{
		SubResourceUpdate: func(
			ctx context.Context,
			c client.Client,
			subResourceName string,
			obj client.Object,
			opts ...client.SubResourceUpdateOption,
		) error {
			if subResourceName == "status" && updateCalls.Add(1) == 1 {
				return apierrors.NewConflict(
					schema.GroupResource{Group: v1beta1.GroupVersion.Group, Resource: "flinkclusters"},
					obj.GetName(),
					errors.New("simulated conflict"),
				)
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	var desiredJob = &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Args: []string{"standalone-job", "--fromSavepoint", "gs://bucket/new-savepoint"},
		}}},
	}}}
	var reconciler = &ClusterReconciler{
		k8sClient: interceptedClient,
		observed:  ObservedClusterState{cluster: cluster},
		desired:   model.DesiredClusterState{Job: desiredJob},
	}

	assert.NilError(t, reconciler.updateJobDeployStatus(context.Background()))
	assert.Equal(t, updateCalls.Load(), int32(2))

	var updated v1beta1.FlinkCluster
	assert.NilError(t, fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace},
		&updated,
	))
	assert.Equal(t, updated.Status.Components.Job.State, v1beta1.JobStateUpdating)
	assert.Equal(t, updated.Status.Components.Job.StartTime, "")
	assert.Assert(t, updated.Status.Components.Job.DeployTime != "")
	assert.Equal(t, updated.Status.Components.Job.FromSavepoint, "gs://bucket/new-savepoint")
	assert.Equal(t, updated.Status.Components.Job.SavepointLocation, "gs://bucket/new-savepoint")
}

func TestReconcileJobDeletesSubmitterOlderThanCurrentRevision(t *testing.T) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var applicationMode = v1beta1.JobModeApplication
	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{Mode: &applicationMode},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{State: v1beta1.JobStateUpdating, FinalSavepoint: true},
			},
			Revision: v1beta1.RevisionStatus{
				CurrentRevision: "cluster-after-hpa-scale-2",
				NextRevision:    "cluster-update-3",
			},
		},
	}
	var oldSubmitter = &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      "cluster-jobmanager",
		Namespace: cluster.Namespace,
		Labels: map[string]string{
			RevisionNameLabel: "cluster-before-hpa-scale",
		},
	}}
	var desiredJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      oldSubmitter.Name,
			Namespace: oldSubmitter.Namespace,
			Labels: map[string]string{
				RevisionNameLabel: "cluster-update",
			},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"standalone-job"}}}},
		}},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, oldSubmitter).
		Build()
	var reconciler = &ClusterReconciler{
		k8sClient: fakeClient,
		observed: ObservedClusterState{
			cluster: cluster,
			flinkJobSubmitter: FlinkJobSubmitter{
				job: oldSubmitter,
			},
		},
		desired: model.DesiredClusterState{Job: desiredJob},
	}

	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	var submitter batchv1.Job
	err = fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: oldSubmitter.Name, Namespace: oldSubmitter.Namespace},
		&submitter,
	)
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestReconcileJobDeletesCompletedSubmitterForDetachedJobRestart(t *testing.T) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var detachedMode = v1beta1.JobModeDetached
	var restartPolicy = v1beta1.JobRestartPolicyFromSavepointOnFailure
	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{
				Mode:          &detachedMode,
				RestartPolicy: &restartPolicy,
			},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{State: v1beta1.JobStateFailed},
			},
			Revision: v1beta1.RevisionStatus{
				CurrentRevision: "cluster-current-1",
				NextRevision:    "cluster-current-1",
			},
		},
	}
	var completedSubmitter = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-jobmanager",
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				RevisionNameLabel: "cluster-current",
			},
		},
		Status: batchv1.JobStatus{Succeeded: 1},
	}
	var desiredJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      completedSubmitter.Name,
			Namespace: completedSubmitter.Namespace,
			Labels: map[string]string{
				RevisionNameLabel: "cluster-current",
			},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"run"}}}},
		}},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, completedSubmitter).
		Build()
	var reconciler = &ClusterReconciler{
		k8sClient: fakeClient,
		observed: ObservedClusterState{
			cluster: cluster,
			flinkJobSubmitter: FlinkJobSubmitter{
				job: completedSubmitter,
			},
		},
		desired: model.DesiredClusterState{Job: desiredJob},
	}

	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	var submitter batchv1.Job
	err = fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: completedSubmitter.Name, Namespace: completedSubmitter.Namespace},
		&submitter,
	)
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestReconcileJobKeepsSubmitterAtNextRevision(t *testing.T) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var applicationMode = v1beta1.JobModeApplication
	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{Mode: &applicationMode},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{State: v1beta1.JobStateUpdating},
			},
			Revision: v1beta1.RevisionStatus{
				CurrentRevision: "cluster-current-1",
				NextRevision:    "cluster-next-2",
			},
		},
	}
	var nextRevisionSubmitter = &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      "cluster-jobmanager",
		Namespace: cluster.Namespace,
		Labels: map[string]string{
			RevisionNameLabel: "cluster-next",
		},
	}}
	var desiredJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nextRevisionSubmitter.Name,
			Namespace: nextRevisionSubmitter.Namespace,
			Labels: map[string]string{
				RevisionNameLabel: "cluster-next",
			},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"standalone-job"}}}},
		}},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, nextRevisionSubmitter).
		Build()
	var reconciler = &ClusterReconciler{
		k8sClient: fakeClient,
		observed: ObservedClusterState{
			cluster: cluster,
			flinkJobSubmitter: FlinkJobSubmitter{
				job: nextRevisionSubmitter,
			},
		},
		desired: model.DesiredClusterState{Job: desiredJob},
	}

	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	var submitter batchv1.Job
	assert.NilError(t, fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: nextRevisionSubmitter.Name, Namespace: nextRevisionSubmitter.Namespace},
		&submitter,
	))
}

func TestReconcileJobResubmitsSucceededJobStoppedForUpdate(t *testing.T) {
	// given: a job stopped with a final savepoint for an update
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{
					State:          v1beta1.JobStateSucceeded,
					FinalSavepoint: true,
				},
			},
			Savepoint: &v1beta1.SavepointStatus{
				TriggerReason: v1beta1.SavepointReasonUpdate,
				State:         v1beta1.SavepointStateSucceeded,
			},
			Revision: v1beta1.RevisionStatus{
				CurrentRevision: "cluster-current-1",
				NextRevision:    "cluster-current-1",
			},
		},
	}
	var desiredJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-jobmanager", Namespace: cluster.Namespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"run"}}}},
		}},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		Build()
	var reconciler = &ClusterReconciler{
		k8sClient: fakeClient,
		observed:  ObservedClusterState{cluster: cluster},
		desired:   model.DesiredClusterState{Job: desiredJob},
	}

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: a new job submitter is created
	var submitter batchv1.Job
	assert.NilError(t, fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: desiredJob.Name, Namespace: desiredJob.Namespace},
		&submitter,
	))
}

func TestReconcileJobDoesNotResubmitNormallySucceededJobWithPreviousUpdateSavepoint(t *testing.T) {
	// given: a normally succeeded job with an earlier update savepoint
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{
					State:          v1beta1.JobStateSucceeded,
					FinalSavepoint: false,
				},
			},
			Savepoint: &v1beta1.SavepointStatus{
				TriggerReason: v1beta1.SavepointReasonUpdate,
				State:         v1beta1.SavepointStateSucceeded,
			},
		},
	}
	var desiredJob = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-jobmanager", Namespace: cluster.Namespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"run"}}}},
		}},
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		Build()
	var reconciler = &ClusterReconciler{
		k8sClient: fakeClient,
		observed:  ObservedClusterState{cluster: cluster},
		desired:   model.DesiredClusterState{Job: desiredJob},
	}

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: no new job submitter is created
	var submitter batchv1.Job
	err = fakeClient.Get(
		context.Background(),
		types.NamespacedName{Name: desiredJob.Name, Namespace: desiredJob.Namespace},
		&submitter,
	)
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestTrySuspendJobUsesStopWithSavepoint(t *testing.T) {
	// given: a running job configured to use native savepoints
	var stopBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/jobs/job-123/stop" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		body, err := io.ReadAll(r.Body)
		assert.NilError(t, err)
		assert.NilError(t, json.Unmarshal(body, &stopBody))
		w.Header().Set("Content-Type", "application/json")
		_, err = fmt.Fprint(w, `{"request-id": "trigger-update"}`)
		assert.NilError(t, err)
	}))
	defer server.Close()

	savepointsDir := "s3://bucket/savepoints"
	formatType := v1beta1.SavepointFormatTypeNative
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	cluster.Spec.FlinkVersion = "2.0.0"
	cluster.Spec.Job.SavepointFormatType = &formatType
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: the job is suspended
	status, err := reconciler.trySuspendJob(context.Background())

	// then: stop-with-savepoint is triggered with the expected settings
	assert.NilError(t, err)
	assert.Assert(t, status != nil)
	assert.Equal(t, status.State, v1beta1.SavepointStateInProgress)
	assert.Equal(t, status.JobID, "job-123")
	assert.Equal(t, status.TriggerID, "trigger-update")
	assert.Equal(t, status.TriggerReason, v1beta1.SavepointReasonUpdate)
	assert.Equal(t, status.FormatType, v1beta1.SavepointFormatTypeNative)
	assert.DeepEqual(t, stopBody, map[string]interface{}{
		"targetDirectory": savepointsDir,
		"drain":           false,
		"formatType":      "NATIVE",
	})
}

func TestTrySuspendJobRecordsStopTriggerFailure(t *testing.T) {
	// given: a Flink API that rejects the stop request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, r.Method, http.MethodPost)
		assert.Equal(t, r.URL.Path, "/jobs/job-123/stop")
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}))
	defer server.Close()

	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: the job is suspended
	status, err := reconciler.trySuspendJob(context.Background())

	// then: the trigger failure is returned and recorded
	requireError(t, err)
	assert.Assert(t, status != nil)
	assert.Equal(t, status.State, v1beta1.SavepointStateTriggerFailed)
	assert.Equal(t, status.JobID, "job-123")
	assert.Equal(t, status.TriggerID, "")
	assert.Equal(t, status.TriggerReason, v1beta1.SavepointReasonUpdate)
	assert.Assert(t, status.Message != "")
}

func TestTrySuspendJobRetriesStopAfterTriggerFailure(t *testing.T) {
	// given: a previous stop trigger failed and is ready to retry
	var stopCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stopCalls.Add(1)
		assert.Equal(t, r.Method, http.MethodPost)
		assert.Equal(t, r.URL.Path, "/jobs/job-123/stop")
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprint(w, `{"request-id": "trigger-retry"}`)
		assert.NilError(t, err)
	}))
	defer server.Close()

	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	cluster.Status.Savepoint = &v1beta1.SavepointStatus{
		JobID:         "job-123",
		TriggerReason: v1beta1.SavepointReasonUpdate,
		State:         v1beta1.SavepointStateTriggerFailed,
		UpdateTime:    "2000-01-01T00:00:00Z",
	}
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: the job is suspended again
	status, err := reconciler.trySuspendJob(context.Background())

	// then: a new stop-with-savepoint request is triggered
	assert.NilError(t, err)
	assert.Assert(t, status != nil)
	assert.Equal(t, status.State, v1beta1.SavepointStateInProgress)
	assert.Equal(t, status.TriggerID, "trigger-retry")
	assert.Equal(t, status.TriggerReason, v1beta1.SavepointReasonUpdate)
	assert.Equal(t, stopCalls.Load(), int32(1))
}

func TestTrySuspendJobDoesNotRepeatStopAfterSavepointSucceeds(t *testing.T) {
	// given: the job already stopped with a successful final savepoint
	var stopCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stopCalls.Add(1)
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	cluster.Status.Components.Job.FinalSavepoint = true
	cluster.Status.Savepoint = &v1beta1.SavepointStatus{
		JobID:         "job-123",
		TriggerID:     "trigger-update",
		TriggerReason: v1beta1.SavepointReasonUpdate,
		State:         v1beta1.SavepointStateSucceeded,
	}
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: job suspension is retried
	status, err := reconciler.trySuspendJob(context.Background())

	// then: no additional stop request is sent
	assert.NilError(t, err)
	assert.Assert(t, status == nil)
	assert.Equal(t, stopCalls.Load(), int32(0))
}

func TestTrySuspendJobStopsAgainAfterApplicationResumes(t *testing.T) {
	// given: an application job resumed after a previous update savepoint
	var stopCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stopCalls.Add(1)
		assert.Equal(t, r.Method, http.MethodPost)
		assert.Equal(t, r.URL.Path, "/jobs/job-123/stop")
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprint(w, `{"request-id": "trigger-next-update"}`)
		assert.NilError(t, err)
	}))
	defer server.Close()

	savepointsDir := "s3://bucket/savepoints"
	applicationMode := v1beta1.JobModeApplication
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	cluster.Spec.Job.Mode = &applicationMode
	cluster.Status.Components.Job.FinalSavepoint = false
	cluster.Status.Savepoint = &v1beta1.SavepointStatus{
		JobID:         "job-123",
		TriggerID:     "trigger-previous-update",
		TriggerReason: v1beta1.SavepointReasonUpdate,
		State:         v1beta1.SavepointStateSucceeded,
	}
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: the resumed job is suspended
	status, err := reconciler.trySuspendJob(context.Background())

	// then: a new stop-with-savepoint request is triggered
	assert.NilError(t, err)
	assert.Assert(t, status != nil)
	assert.Equal(t, status.State, v1beta1.SavepointStateInProgress)
	assert.Equal(t, status.TriggerID, "trigger-next-update")
	assert.Equal(t, status.TriggerReason, v1beta1.SavepointReasonUpdate)
	assert.Equal(t, stopCalls.Load(), int32(1))
}

func TestCancelFlinkJob_StopWithSavepoint_Success(t *testing.T) {
	// given: Flink REST API that completes savepoint after 2 in-progress polls
	var pollCount atomic.Int32
	var stopBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/job-123/stop":
			body, err := io.ReadAll(r.Body)
			assert.NilError(t, err)
			assert.NilError(t, json.Unmarshal(body, &stopBody))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"request-id": "trigger-abc"}`)

		case r.Method == http.MethodGet && r.URL.Path == "/jobs/job-123/savepoints/trigger-abc":
			w.Header().Set("Content-Type", "application/json")
			n := pollCount.Add(1)
			if n < 3 {
				fmt.Fprint(w, `{"status":{"id":"IN_PROGRESS"}}`)
			} else {
				fmt.Fprint(w, `{"status":{"id":"COMPLETED"},"operation":{"location":"s3://bucket/sp-1"}}`)
			}

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running Flink 1.15 cluster with native savepoints configured
	savepointsDir := "s3://bucket/savepoints"
	formatType := v1beta1.SavepointFormatTypeNative
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	cluster.Spec.FlinkVersion = "1.15.0"
	cluster.Spec.Job.SavepointFormatType = &formatType
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=true
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", true)

	// then: no error is returned
	requireNoError(t, err)

	// and: savepoint status was polled multiple times
	if pollCount.Load() < 3 {
		t.Errorf("expected at least 3 savepoint status polls, got %d", pollCount.Load())
	}

	// and: cluster status reflects a successful savepoint with correct metadata
	sp := requireSavepointStatus(t, reconciler, cluster)
	if sp.State != v1beta1.SavepointStateSucceeded {
		t.Errorf("expected savepoint state %q, got %q", v1beta1.SavepointStateSucceeded, sp.State)
	}
	if sp.TriggerReason != v1beta1.SavepointReasonJobCancel {
		t.Errorf("expected trigger reason %q, got %q", v1beta1.SavepointReasonJobCancel, sp.TriggerReason)
	}
	if sp.TriggerID != "trigger-abc" {
		t.Errorf("expected trigger ID %q, got %q", "trigger-abc", sp.TriggerID)
	}
	if sp.FormatType != v1beta1.SavepointFormatTypeNative {
		t.Errorf("expected format type %q, got %q", v1beta1.SavepointFormatTypeNative, sp.FormatType)
	}
	assert.DeepEqual(t, stopBody, map[string]interface{}{
		"targetDirectory": savepointsDir,
		"drain":           false,
		"formatType":      "NATIVE",
	})

	// and: the job status records the savepoint location as the job's final savepoint
	job := requireJobStatus(t, reconciler, cluster)
	if job.SavepointLocation != "s3://bucket/sp-1" {
		t.Errorf("expected job savepoint location %q, got %q", "s3://bucket/sp-1", job.SavepointLocation)
	}
	if !job.FinalSavepoint {
		t.Error("expected job final savepoint to be true")
	}
}

func TestCancelFlinkJob_StopWithSavepoint_SavepointFails(t *testing.T) {
	// given: Flink REST API that reports a failed savepoint
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/job-123/stop":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"request-id": "trigger-abc"}`)

		case r.Method == http.MethodGet && r.URL.Path == "/jobs/job-123/savepoints/trigger-abc":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":{"id":"COMPLETED"},"operation":{"failure-cause":{"class":"java.io.IOException","stack-trace":"java.io.IOException: Savepoint failed\n\tat ..."}}}`)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running cluster with savepoints configured
	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=true
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", true)

	// then: an error is returned
	requireError(t, err)

	// and: cluster status reflects a failed savepoint
	sp := requireSavepointStatus(t, reconciler, cluster)
	if sp.State != v1beta1.SavepointStateFailed {
		t.Errorf("expected savepoint state %q, got %q", v1beta1.SavepointStateFailed, sp.State)
	}
}

func TestCancelFlinkJob_StopWithSavepoint_TriggerFails(t *testing.T) {
	// given: Flink REST API that returns 500 on stop request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/job-123/stop":
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running cluster with savepoints configured
	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=true
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", true)

	// then: an error is returned
	requireError(t, err)
	// and: no savepoint status is written to the cluster status
	assertNoSavepointStatus(t, reconciler, cluster)
}

func TestCancelFlinkJob_WithoutSavepoint(t *testing.T) {
	// given: Flink REST API that accepts cancel requests
	var cancelCalled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/jobs/job-123":
			cancelCalled.Store(true)
			w.WriteHeader(http.StatusAccepted)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running cluster with savepoints configured
	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, nil)
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=false
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", false)

	// then: no error is returned
	requireNoError(t, err)
	// and: the job was cancelled without savepoint
	assertCancelCalled(t, &cancelCalled)
	// and: no savepoint status is written to the cluster status
	assertNoSavepointStatus(t, reconciler, cluster)
}

func TestCancelFlinkJob_NoSavepointsDir_FallsBackToCancel(t *testing.T) {
	// given: Flink REST API that accepts cancel requests
	var cancelCalled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/jobs/job-123":
			cancelCalled.Store(true)
			w.WriteHeader(http.StatusAccepted)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running cluster without savepointsDir configured
	cluster := newTestClusterWithJob(nil, nil)
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=true
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", true)

	// then: no error is returned
	requireNoError(t, err)
	// and: the job was cancelled without savepoint
	assertCancelCalled(t, &cancelCalled)
	// and: no savepoint status is written to the cluster status
	assertNoSavepointStatus(t, reconciler, cluster)
}

func TestCancelFlinkJob_StopWithSavepoint_Timeout(t *testing.T) {
	// given: Flink REST API that always reports savepoint in progress
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/job-123/stop":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"request-id": "trigger-abc"}`)

		case r.Method == http.MethodGet && r.URL.Path == "/jobs/job-123/savepoints/trigger-abc":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":{"id":"IN_PROGRESS"}}`)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// and: a running cluster with a short checkpointing timeout
	savepointsDir := "s3://bucket/savepoints"
	cluster := newTestClusterWithJob(&savepointsDir, map[string]string{
		"execution.checkpointing.timeout": "500ms",
	})
	reconciler := newTestReconciler(cluster, newRedirectingHTTPClient(server.URL))

	// when: cancelFlinkJob is called with takeSavepoint=true
	err := reconciler.cancelFlinkJob(context.Background(), "job-123", true)

	// then: a timeout error is returned
	requireError(t, err, "timed out")

	// and: cluster status reflects a failed savepoint
	sp := requireSavepointStatus(t, reconciler, cluster)
	if sp.State != v1beta1.SavepointStateFailed {
		t.Errorf("expected savepoint state %q, got %q", v1beta1.SavepointStateFailed, sp.State)
	}
}

func TestGetUpdateSavepointRequeueInterval(t *testing.T) {
	now := time.Date(2026, time.September, 9, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name             string
		savepointAge     time.Duration
		expectedInterval time.Duration
	}{
		{name: "savepoint up to four seconds old", savepointAge: 4 * time.Second, expectedInterval: time.Second},
		{name: "savepoint up to ten seconds old", savepointAge: 10 * time.Second, expectedInterval: 2 * time.Second},
		{name: "savepoint up to thirty seconds old", savepointAge: 30 * time.Second, expectedInterval: 5 * time.Second},
		{name: "older savepoint", savepointAge: 31 * time.Second, expectedInterval: 10 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given: an update savepoint in progress
			savepoint := &v1beta1.SavepointStatus{
				TriggerReason: v1beta1.SavepointReasonUpdate,
				State:         v1beta1.SavepointStateInProgress,
				TriggerTime:   now.Add(-tt.savepointAge).Format(time.RFC3339),
			}

			// when: the next reconcile is scheduled
			interval := getUpdateSavepointRequeueInterval(savepoint, now)

			// then: the interval reflects the savepoint age
			assert.Equal(t, interval, tt.expectedInterval)
		})
	}
}

func TestGetUpdateSavepointRequeueIntervalUsesDefault(t *testing.T) {
	// given: an update savepoint is no longer in progress
	savepoint := &v1beta1.SavepointStatus{
		TriggerReason: v1beta1.SavepointReasonUpdate,
		State:         v1beta1.SavepointStateSucceeded,
	}

	// when: the next reconcile is scheduled
	interval := getUpdateSavepointRequeueInterval(savepoint, time.Now())

	// then: the normal job check interval is used
	assert.Equal(t, interval, JobCheckInterval)
}

// --- Test helpers ---

// redirectTransport rewrites every request to target the httptest server,
// preserving the original path and query.
type redirectTransport struct {
	target    string
	transport http.RoundTripper
}

func (t *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = t.target[len("http://"):]
	return t.transport.RoundTrip(req)
}

func newTestReconciler(cluster *v1beta1.FlinkCluster, httpClient *http.Client) *ClusterReconciler {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1beta1.FlinkCluster{}).
		WithObjects(cluster).
		Build()

	return &ClusterReconciler{
		k8sClient:   k8sClient,
		flinkClient: flink.NewClient(logr.Discard(), httpClient),
		observed:    ObservedClusterState{cluster: cluster},
		recorder:    record.NewFakeRecorder(16),
	}
}

func newTestClusterWithJob(savepointsDir *string, flinkProperties map[string]string) *v1beta1.FlinkCluster {
	var uiPort int32 = 8081
	return &v1beta1.FlinkCluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "FlinkCluster",
			APIVersion: "flinkoperator.k8s.io/v1beta1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			Job: &v1beta1.JobSpec{
				SavepointsDir: savepointsDir,
			},
			JobManager: &v1beta1.JobManagerSpec{
				Ports: v1beta1.JobManagerPorts{UI: &uiPort},
			},
			FlinkProperties: flinkProperties,
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{
				Job: &v1beta1.JobStatus{
					ID:    "job-123",
					State: v1beta1.JobStateRunning,
				},
			},
		},
	}
}

func newRedirectingHTTPClient(serverURL string) *http.Client {
	return &http.Client{Transport: &redirectTransport{target: serverURL, transport: http.DefaultTransport}}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
}

func requireError(t *testing.T, err error, contains ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	for _, s := range contains {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("expected error containing %q, got: %v", s, err)
		}
	}
}

func assertCancelCalled(t *testing.T, called *atomic.Bool) {
	t.Helper()
	if !called.Load() {
		t.Error("expected cancel without savepoint to be called")
	}
}

func requireSavepointStatus(t *testing.T, reconciler *ClusterReconciler, cluster *v1beta1.FlinkCluster) *v1beta1.SavepointStatus {
	t.Helper()
	updated := &v1beta1.FlinkCluster{}
	if err := reconciler.k8sClient.Get(context.Background(),
		types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, updated); err != nil {
		t.Fatalf("failed to get cluster: %v", err)
	}
	if updated.Status.Savepoint == nil {
		t.Fatal("expected savepoint status to be set")
	}
	return updated.Status.Savepoint
}

func requireJobStatus(t *testing.T, reconciler *ClusterReconciler, cluster *v1beta1.FlinkCluster) *v1beta1.JobStatus {
	t.Helper()
	updated := &v1beta1.FlinkCluster{}
	if err := reconciler.k8sClient.Get(context.Background(),
		types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, updated); err != nil {
		t.Fatalf("failed to get cluster: %v", err)
	}
	if updated.Status.Components.Job == nil {
		t.Fatal("expected job status to be set")
	}
	return updated.Status.Components.Job
}

func assertNoSavepointStatus(t *testing.T, reconciler *ClusterReconciler, cluster *v1beta1.FlinkCluster) {
	t.Helper()
	updated := &v1beta1.FlinkCluster{}
	if err := reconciler.k8sClient.Get(context.Background(),
		types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, updated); err != nil {
		t.Fatalf("failed to get cluster: %v", err)
	}
	if updated.Status.Savepoint != nil {
		t.Errorf("expected no savepoint status, got %+v", updated.Status.Savepoint)
	}
}

func newJobManagerDeploymentReconcilerTestCluster(jobStatus *v1beta1.JobStatus, revision v1beta1.RevisionStatus) *v1beta1.FlinkCluster {
	var applicationMode = v1beta1.JobModeApplication
	return &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
		Spec: v1beta1.FlinkClusterSpec{
			JobManager: &v1beta1.JobManagerSpec{DeploymentType: v1beta1.JobManagerDeploymentTypeDeployment},
			Job:        &v1beta1.JobSpec{Mode: &applicationMode},
		},
		Status: v1beta1.FlinkClusterStatus{
			Components: v1beta1.FlinkClusterComponentsStatus{Job: jobStatus},
			Revision:   revision,
		},
	}
}

func newJobManagerDeploymentReconcilerTest(
	t *testing.T,
	cluster *v1beta1.FlinkCluster,
	observedDeployment *appsv1.Deployment,
	desiredDeployment *appsv1.Deployment) (*ClusterReconciler, client.WithWatch) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, appsv1.AddToScheme(scheme))
	assert.NilError(t, corev1.AddToScheme(scheme))
	assert.NilError(t, batchv1.AddToScheme(scheme))

	var objects = []client.Object{cluster}
	if observedDeployment != nil {
		objects = append(objects, observedDeployment)
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(objects...).
		Build()
	return &ClusterReconciler{
		k8sClient: fakeClient,
		observed: ObservedClusterState{
			cluster:           cluster,
			flinkJobSubmitter: FlinkJobSubmitter{deployment: observedDeployment},
		},
		desired: model.DesiredClusterState{JmDeployment: desiredDeployment},
	}, fakeClient
}

func newJobManagerDeploymentForRevision(revision string, args ...string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-jobmanager",
			Namespace: "default",
			Labels:    map[string]string{RevisionNameLabel: revision},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: args}}},
		}},
	}
}

func TestReconcileJobDeletesJobManagerDeploymentOfPreviousRevision(t *testing.T) {
	// given: a job stopped for an update whose JobManager Deployment is at the previous revision
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateUpdating, FinalSavepoint: true},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-next-2"})
	var oldDeployment = newJobManagerDeploymentForRevision("cluster-current")
	var reconciler, fakeClient = newJobManagerDeploymentReconcilerTest(
		t, cluster, oldDeployment, newJobManagerDeploymentForRevision("cluster-next"))

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the old JobManager Deployment is deleted
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(oldDeployment), &appsv1.Deployment{})
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestReconcileJobCreatesJobManagerDeploymentFromUpdateSavepoint(t *testing.T) {
	// given: a job stopped with a final savepoint for an update, after the old Deployment was deleted
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateUpdating, FinalSavepoint: true},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-next-2"})
	var desiredDeployment = newJobManagerDeploymentForRevision(
		"cluster-next", "standalone-job", "--fromSavepoint", "gs://bucket/savepoint-1")
	var reconciler, fakeClient = newJobManagerDeploymentReconcilerTest(t, cluster, nil, desiredDeployment)

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the next JobManager Deployment is created and the job is restored from the savepoint
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(desiredDeployment), &appsv1.Deployment{}))
	var updated v1beta1.FlinkCluster
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &updated))
	assert.Equal(t, updated.Status.Components.Job.FromSavepoint, "gs://bucket/savepoint-1")
	assert.Assert(t, updated.Status.Components.Job.DeployTime != "")
}

func TestReconcileJobWaitsForOldJobManagerPodsBeforeReplacement(t *testing.T) {
	// given: an update with a final savepoint; the old Deployment is gone but its pod still exists
	ctx := context.Background()
	const jobID = "0123456789abcdef0123456789abcdef"
	const savepoint = "gs://bucket/savepoint-1"
	cluster := newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{ID: jobID, State: v1beta1.JobStateUpdating, FinalSavepoint: true},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-next-2"})
	desired := newJobManagerDeploymentForRevision("cluster-next",
		"standalone-job", "--job-id", jobID, "--fromSavepoint", savepoint)
	reconciler, fakeClient := newJobManagerDeploymentReconcilerTest(t, cluster, nil, desired)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old-jobmanager", Namespace: cluster.Namespace,
		Labels: map[string]string{"cluster": cluster.Name, "component": "jobmanager"},
	}}
	assert.NilError(t, fakeClient.Create(ctx, pod))

	for i := 0; i < 3; i++ {
		// when: the job is reconciled repeatedly while the old remaining pod
		result, err := reconciler.reconcileJob(ctx)
		assert.NilError(t, err)

		// then: replacement is deferred and the job status stays unchanged
		assert.Equal(t, result, requeueResult)
		assert.Assert(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), &appsv1.Deployment{})))
		var updated v1beta1.FlinkCluster
		assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(cluster), &updated))
		assert.DeepEqual(t, updated.Status.Components.Job, cluster.Status.Components.Job)
	}

	// when: the old pod is fully removed and the job is reconciled again
	assert.NilError(t, fakeClient.Delete(ctx, pod))
	result, err := reconciler.reconcileJob(ctx)
	assert.NilError(t, err)
	assert.Equal(t, result, requeueResult)

	// then: the replacement is created with the same job ID and the final savepoint
	var created appsv1.Deployment
	assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), &created))
	assert.DeepEqual(t, created.Spec.Template.Spec.Containers, desired.Spec.Template.Spec.Containers)
	var updated v1beta1.FlinkCluster
	assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(cluster), &updated))
	assert.Equal(t, updated.Status.Components.Job.ID, jobID)
	assert.Equal(t, updated.Status.Components.Job.FromSavepoint, savepoint)
	assert.Assert(t, updated.Status.Components.Job.DeployTime != "")
}

func TestReconcileJobWaitsForOldJobManagerPodsBeforeReplacementJob(t *testing.T) {
	// given: a Job mode update with a final savepoint; the old JobManager Job is gone but its pod still exists
	ctx := context.Background()
	cluster := newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateUpdating, FinalSavepoint: true},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-next-2"})
	cluster.Spec.JobManager.DeploymentType = v1beta1.JobManagerDeploymentTypeJob
	reconciler, fakeClient := newJobManagerDeploymentReconcilerTest(t, cluster, nil, nil)
	desired := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-jobmanager", Namespace: cluster.Namespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{}}},
		}},
	}
	reconciler.desired.Job = desired
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old-jobmanager", Namespace: cluster.Namespace,
		Labels: map[string]string{"cluster": cluster.Name, "component": "jobmanager"},
	}}
	assert.NilError(t, fakeClient.Create(ctx, pod))

	// when: the job is reconciled while the old pod remains
	result, err := reconciler.reconcileJob(ctx)
	assert.NilError(t, err)

	// then: the replacement Job is not created
	assert.Equal(t, result, requeueResult)
	assert.Assert(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), &batchv1.Job{})))

	// when: the old pod is removed and the job is reconciled again
	assert.NilError(t, fakeClient.Delete(ctx, pod))
	_, err = reconciler.reconcileJob(ctx)
	assert.NilError(t, err)

	// then: the replacement Job is created
	assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), &batchv1.Job{}))
}

func TestReconcileJobDeletesJobManagerDeploymentOfStoppedJob(t *testing.T) {
	// given: a failed job whose cleanup policy removes the JobManager Deployment
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateFailed},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-current-1"})
	var deployment = newJobManagerDeploymentForRevision("cluster-current")
	var reconciler, fakeClient = newJobManagerDeploymentReconcilerTest(t, cluster, deployment, nil)

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the JobManager Deployment is deleted
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(deployment), &appsv1.Deployment{})
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestReconcileJobDoesNotRestartFailedJobWithJobManagerDeployment(t *testing.T) {
	// given: a failed job with restartPolicy FromSavepointOnFailure and a JobManager Deployment
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateFailed, SavepointLocation: "gs://bucket/savepoint-1"},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-current-1"})
	var restartPolicy = v1beta1.JobRestartPolicyFromSavepointOnFailure
	cluster.Spec.Job.RestartPolicy = &restartPolicy
	var deployment = newJobManagerDeploymentForRevision("cluster-current")
	var reconciler, fakeClient = newJobManagerDeploymentReconcilerTest(
		t, cluster, deployment, newJobManagerDeploymentForRevision("cluster-current"))

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the restart policy has no effect, the Deployment is kept and no new deploy is recorded
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(deployment), &appsv1.Deployment{}))
	var updated v1beta1.FlinkCluster
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &updated))
	assert.Equal(t, updated.Status.Components.Job.DeployTime, "")
}

func TestReconcileJobScalesDownJobManagerDeploymentOfTerminatedJob(t *testing.T) {
	// given: a succeeded job whose cleanup policy keeps the JobManager Deployment, which still runs a pod
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateSucceeded},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-current-1"})
	var running, stopped int32 = 1, 0
	var deployment = newJobManagerDeploymentForRevision("cluster-current")
	deployment.Spec.Replicas = &running
	var desiredDeployment = newJobManagerDeploymentForRevision("cluster-current")
	desiredDeployment.Spec.Replicas = &stopped
	var reconciler, fakeClient = newJobManagerDeploymentReconcilerTest(t, cluster, deployment, desiredDeployment)

	// when: the job is reconciled
	result, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the Deployment is kept without a pod, like a finished JobManager Job
	var scaled appsv1.Deployment
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(deployment), &scaled))
	assert.Equal(t, *scaled.Spec.Replicas, stopped)
	assert.Equal(t, result, ctrl.Result{})
}

func TestReconcileJobRequeuesLostJobWithJobManagerDeployment(t *testing.T) {
	// given: a job lost moments ago whose JobManager Deployment may still recover it
	var lostTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var cluster = newJobManagerDeploymentReconcilerTestCluster(
		&v1beta1.JobStatus{State: v1beta1.JobStateLost, CompletionTime: &metav1.Time{Time: lostTime}},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-current-1"})
	var deployment = newJobManagerDeploymentForRevision("cluster-current")
	var reconciler, _ = newJobManagerDeploymentReconcilerTest(t, cluster, deployment, deployment.DeepCopy())
	reconciler.observed.observeTime = lostTime.Add(time.Minute)

	// when: the job is reconciled
	result, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: the job is checked again before the recovery timeout
	assert.Equal(t, result, requeueResult)
}

func TestReconcileJobManagerServiceUpdatesInPlaceOnRecreateOnUpdate(t *testing.T) {
	recreate := true
	tests := []struct {
		name           string
		observedType   corev1.ServiceType
		observedIP     string
		desiredType    corev1.ServiceType
		desiredIP      string
		expectDeleted  bool
		expectRevision string
	}{
		{
			name:           "same ClusterIP service updates in place and preserves ClusterIP",
			observedType:   corev1.ServiceTypeClusterIP,
			observedIP:     "10.160.149.189",
			desiredType:    corev1.ServiceTypeClusterIP,
			desiredIP:      "",
			expectDeleted:  false,
			expectRevision: "cluster-next",
		},
		{
			name:          "different service type falls back to delete and recreate",
			observedType:  corev1.ServiceTypeClusterIP,
			observedIP:    "10.160.149.189",
			desiredType:   corev1.ServiceTypeNodePort,
			desiredIP:     "",
			expectDeleted: true,
		},
		{
			name:          "ClusterIP to headless transition falls back to delete and recreate",
			observedType:  corev1.ServiceTypeClusterIP,
			observedIP:    "10.160.149.189",
			desiredType:   corev1.ServiceTypeClusterIP,
			desiredIP:     corev1.ClusterIPNone,
			expectDeleted: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NilError(t, corev1.AddToScheme(scheme))
			assert.NilError(t, v1beta1.AddToScheme(scheme))

			observedSvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster-jobmanager",
					Namespace: "default",
					Labels: map[string]string{
						RevisionNameLabel: "cluster-old",
					},
				},
				Spec: corev1.ServiceSpec{
					Type:      tc.observedType,
					ClusterIP: tc.observedIP,
				},
			}
			desiredSvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster-jobmanager",
					Namespace: "default",
					Labels: map[string]string{
						RevisionNameLabel: "cluster-next",
					},
				},
				Spec: corev1.ServiceSpec{
					Type:      tc.desiredType,
					ClusterIP: tc.desiredIP,
				},
			}

			cluster := &v1beta1.FlinkCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
				Spec: v1beta1.FlinkClusterSpec{
					RecreateOnUpdate: &recreate,
				},
				Status: v1beta1.FlinkClusterStatus{
					Revision: v1beta1.RevisionStatus{
						CurrentRevision: "cluster-old-1",
						NextRevision:    "cluster-next-2",
					},
					Components: v1beta1.FlinkClusterComponentsStatus{
						Job: &v1beta1.JobStatus{State: v1beta1.JobStateUpdating},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(observedSvc).
				Build()
			reconciler := &ClusterReconciler{
				k8sClient: fakeClient,
				observed: ObservedClusterState{
					cluster:     cluster,
					jmService:   observedSvc,
					updateState: UpdateStateInProgress,
				},
				desired: model.DesiredClusterState{
					JmService: desiredSvc,
				},
			}

			err := reconciler.reconcileJobManagerService(context.Background())
			assert.NilError(t, err)

			var got corev1.Service
			getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(observedSvc), &got)
			if tc.expectDeleted {
				assert.Assert(t, apierrors.IsNotFound(getErr))
			} else {
				assert.NilError(t, getErr)
				assert.Equal(t, got.Spec.ClusterIP, tc.observedIP)
				assert.Equal(t, got.Labels[RevisionNameLabel], tc.expectRevision)
			}
		})
	}
}

const (
	haTestClusterID = "cluster-ha"
	haTestJobID     = "0123456789abcdef0123456789abcdef"
)

// newHATestCluster returns an HA application cluster with a JobManager Deployment whose job was
// stopped for an update to revision "cluster-next-2".
func newHATestCluster(jobStatus *v1beta1.JobStatus, revision v1beta1.RevisionStatus) *v1beta1.FlinkCluster {
	var cluster = newJobManagerDeploymentReconcilerTestCluster(jobStatus, revision)
	cluster.Spec.FlinkProperties = map[string]string{
		"high-availability.type":       "kubernetes",
		"kubernetes.cluster-id":        haTestClusterID,
		"high-availability.storageDir": "gs://bucket/ha",
	}
	return cluster
}

func newHAUpdateTestCluster() *v1beta1.FlinkCluster {
	return newHATestCluster(
		&v1beta1.JobStatus{ID: haTestJobID, State: v1beta1.JobStateUpdating, FinalSavepoint: true},
		v1beta1.RevisionStatus{CurrentRevision: "cluster-current-1", NextRevision: "cluster-next-2"})
}

// newFlinkNativeConfigMap returns a ConfigMap with the labels Flink sets on its HA ConfigMaps.
func newFlinkNativeConfigMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: "default",
		UID:       types.UID("uid-" + name),
		Labels:    map[string]string{"app": haTestClusterID, "type": "flink-native-kubernetes"},
	}}
}

// newHAReconcilerTest returns a reconciler that observed the given ConfigMaps as the cluster's
// Flink-native ConfigMaps and wants to create the JobManager Deployment of the next revision.
func newHAReconcilerTest(
	t *testing.T,
	cluster *v1beta1.FlinkCluster,
	updateState UpdateState,
	funcs interceptor.Funcs,
	configMaps ...*corev1.ConfigMap) (*ClusterReconciler, client.WithWatch) {
	var scheme = runtime.NewScheme()
	assert.NilError(t, v1beta1.AddToScheme(scheme))
	assert.NilError(t, appsv1.AddToScheme(scheme))
	assert.NilError(t, corev1.AddToScheme(scheme))

	var objects = []client.Object{cluster}
	var observedConfigMaps = &corev1.ConfigMapList{}
	for _, configMap := range configMaps {
		objects = append(objects, configMap)
		observedConfigMaps.Items = append(observedConfigMaps.Items, *configMap.DeepCopy())
	}
	var fakeClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		Build()
	var desired = newJobManagerDeploymentForRevision(getNextRevisionName(&cluster.Status.Revision), "standalone-job")
	return &ClusterReconciler{
		k8sClient: fakeClient,
		recorder:  record.NewFakeRecorder(10),
		observed: ObservedClusterState{
			cluster:               cluster,
			updateState:           updateState,
			flinkNativeConfigMaps: observedConfigMaps,
		},
		desired: model.DesiredClusterState{JmDeployment: desired},
	}, fakeClient
}

func configMapExists(t *testing.T, c client.Client, name string) bool {
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &corev1.ConfigMap{})
	if apierrors.IsNotFound(err) {
		return false
	}
	assert.NilError(t, err)
	return true
}

func TestReconcileJobDeletesHAConfigMapsBeforeCreatingJobManagerDeploymentOfNewRevision(t *testing.T) {
	// given: an update whose old JobManager is gone, with the old HA ConfigMaps and unrelated ones
	var haConfigMaps = []string{
		"cluster-ha-cluster-config-map",
		"cluster-ha-" + haTestJobID + "-config-map",
		"cluster-ha-fedcba9876543210fedcba9876543210-config-map",
	}
	var unrelatedConfigMaps = []string{
		"cluster-ha-configmap",
		"cluster-ha-config-map",
		"cluster-ha-0123456789abcdef0123456789abcde-config-map",
		"cluster-ha-0123456789ABCDEF0123456789ABCDEF-config-map",
		"other-cluster-config-map",
	}
	var configMaps []*corev1.ConfigMap
	for _, name := range append(append([]string{}, haConfigMaps...), unrelatedConfigMaps...) {
		configMaps = append(configMaps, newFlinkNativeConfigMap(name))
	}
	var cluster = newHAUpdateTestCluster()
	var reconciler, fakeClient = newHAReconcilerTest(t, cluster, UpdateStateInProgress, interceptor.Funcs{}, configMaps...)

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())
	assert.NilError(t, err)

	// then: only the HA ConfigMaps are deleted, the JobManager Deployment is created and an event is recorded
	for _, name := range haConfigMaps {
		assert.Assert(t, !configMapExists(t, fakeClient, name), name)
	}
	for _, name := range unrelatedConfigMaps {
		assert.Assert(t, configMapExists(t, fakeClient, name), name)
	}
	assert.NilError(t, fakeClient.Get(context.Background(),
		client.ObjectKeyFromObject(reconciler.desired.JmDeployment), &appsv1.Deployment{}))
}

func TestReconcileJobKeepsHAConfigMapsWhileOldJobManagerPodsRemain(t *testing.T) {
	// given: an update whose old JobManager pod is still terminating
	ctx := context.Background()
	var cluster = newHAUpdateTestCluster()
	var reconciler, fakeClient = newHAReconcilerTest(t, cluster, UpdateStateInProgress, interceptor.Funcs{},
		newFlinkNativeConfigMap("cluster-ha-cluster-config-map"))
	assert.NilError(t, fakeClient.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old-jobmanager", Namespace: cluster.Namespace,
		Labels: map[string]string{"cluster": cluster.Name, "component": "jobmanager"},
	}}))

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(ctx)
	assert.NilError(t, err)

	// then: the old JobManager could still recreate them, so the ConfigMaps are kept for now
	assert.Assert(t, configMapExists(t, fakeClient, "cluster-ha-cluster-config-map"))
}

func TestReconcileJobKeepsHAConfigMapsOutsideOfUpdate(t *testing.T) {
	tests := []struct {
		name      string
		jobStatus *v1beta1.JobStatus
	}{
		{
			// The JobManager Deployment of a running job went missing; its replacement recovers the job from HA.
			name:      "recreated JobManager Deployment",
			jobStatus: &v1beta1.JobStatus{ID: haTestJobID, State: v1beta1.JobStatePending},
		},
		{
			name:      "first deployment",
			jobStatus: &v1beta1.JobStatus{State: v1beta1.JobStatePending},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// given: no update in progress
			var cluster = newHATestCluster(tc.jobStatus,
				v1beta1.RevisionStatus{CurrentRevision: "cluster-next-2", NextRevision: "cluster-next-2"})
			var reconciler, fakeClient = newHAReconcilerTest(t, cluster, UpdateStateNoUpdate, interceptor.Funcs{},
				newFlinkNativeConfigMap("cluster-ha-cluster-config-map"),
				newFlinkNativeConfigMap("cluster-ha-"+haTestJobID+"-config-map"))

			// when: the job is reconciled
			_, err := reconciler.reconcileJob(context.Background())
			assert.NilError(t, err)

			// then: the JobManager Deployment is created and the HA ConfigMaps are kept
			assert.NilError(t, fakeClient.Get(context.Background(),
				client.ObjectKeyFromObject(reconciler.desired.JmDeployment), &appsv1.Deployment{}))
			assert.Assert(t, configMapExists(t, fakeClient, "cluster-ha-cluster-config-map"))
			assert.Assert(t, configMapExists(t, fakeClient, "cluster-ha-"+haTestJobID+"-config-map"))
		})
	}
}

func TestReconcileJobIgnoresHAConfigMapsAlreadyDeleted(t *testing.T) {
	// given: an update whose observed HA ConfigMap was already deleted, for example by Flink
	ctx := context.Background()
	var configMap = newFlinkNativeConfigMap("cluster-ha-cluster-config-map")
	var reconciler, fakeClient = newHAReconcilerTest(t, newHAUpdateTestCluster(), UpdateStateInProgress,
		interceptor.Funcs{}, configMap)
	assert.NilError(t, fakeClient.Delete(ctx, configMap))

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(ctx)

	// then: the new JobManager is created
	assert.NilError(t, err)
	assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(reconciler.desired.JmDeployment), &appsv1.Deployment{}))
}

func TestReconcileJobDoesNotCreateJobManagerDeploymentWhenHAConfigMapDeletionFails(t *testing.T) {
	// given: an update whose HA ConfigMap cannot be deleted
	var cluster = newHAUpdateTestCluster()
	var funcs = interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return fmt.Errorf("delete failed")
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
	var reconciler, fakeClient = newHAReconcilerTest(t, cluster, UpdateStateInProgress, funcs,
		newFlinkNativeConfigMap("cluster-ha-cluster-config-map"))

	// when: the job is reconciled
	_, err := reconciler.reconcileJob(context.Background())

	// then: the error is returned and the JobManager is not started on the old HA metadata
	assert.ErrorContains(t, err, "delete failed")
	assert.Assert(t, apierrors.IsNotFound(fakeClient.Get(context.Background(),
		client.ObjectKeyFromObject(reconciler.desired.JmDeployment), &appsv1.Deployment{})))
	var updated v1beta1.FlinkCluster
	assert.NilError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &updated))
	assert.Equal(t, updated.Status.Components.Job.DeployTime, "")
}

func TestReconcileJobCleansHAConfigMapsOnEveryUpdateOfRollback(t *testing.T) {
	// given: updates A -> B -> A, where the rollback reuses the hash of A with the next revision number
	ctx := context.Background()
	var revisions = []v1beta1.RevisionStatus{
		{CurrentRevision: "cluster-7ccc84f7b6-1", NextRevision: "cluster-5f9c2d81aa-2"},
		{CurrentRevision: "cluster-5f9c2d81aa-2", NextRevision: "cluster-7ccc84f7b6-3"},
	}
	for _, revision := range revisions {
		var cluster = newHATestCluster(
			&v1beta1.JobStatus{ID: haTestJobID, State: v1beta1.JobStateUpdating, FinalSavepoint: true}, revision)
		var reconciler, fakeClient = newHAReconcilerTest(t, cluster, UpdateStateInProgress, interceptor.Funcs{},
			newFlinkNativeConfigMap("cluster-ha-cluster-config-map"),
			newFlinkNativeConfigMap("cluster-ha-"+haTestJobID+"-config-map"))

		// when: the job is reconciled
		_, err := reconciler.reconcileJob(ctx)
		assert.NilError(t, err)

		// then: the HA ConfigMaps of the previous JobManager are deleted before the new one is created
		assert.Assert(t, !configMapExists(t, fakeClient, "cluster-ha-cluster-config-map"))
		assert.Assert(t, !configMapExists(t, fakeClient, "cluster-ha-"+haTestJobID+"-config-map"))
		assert.NilError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(reconciler.desired.JmDeployment), &appsv1.Deployment{}))
	}
}

func TestShouldDeleteHighAvailabilityConfigMaps(t *testing.T) {
	var scaleRevisions = []*appsv1.ControllerRevision{
		{Revision: 1, Data: runtime.RawExtension{Raw: []byte(`{"spec":{"taskManager":{"replicas":1}}}`)}},
		{Revision: 2, Data: runtime.RawExtension{Raw: []byte(`{"spec":{"taskManager":{"replicas":4}}}`)}},
	}
	tests := []struct {
		name   string
		modify func(observed *ObservedClusterState)
		want   bool
	}{
		{name: "update in progress", want: true},
		{name: "no update", modify: func(o *ObservedClusterState) { o.updateState = UpdateStateNoUpdate }},
		{name: "update preparing", modify: func(o *ObservedClusterState) { o.updateState = UpdateStatePreparing }},
		{name: "scale update", modify: func(o *ObservedClusterState) { o.revisions = scaleRevisions }},
		{
			name: "JobManager Job",
			modify: func(o *ObservedClusterState) {
				o.cluster.Spec.JobManager.DeploymentType = v1beta1.JobManagerDeploymentTypeJob
			},
		},
		{
			name:   "high availability disabled",
			modify: func(o *ObservedClusterState) { o.cluster.Spec.FlinkProperties["high-availability.type"] = "NONE" },
		},
		{
			name: "session cluster",
			modify: func(o *ObservedClusterState) {
				var blocking = v1beta1.JobModeBlocking
				o.cluster.Spec.Job.Mode = &blocking
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var observed = &ObservedClusterState{cluster: newHAUpdateTestCluster(), updateState: UpdateStateInProgress}
			if tc.modify != nil {
				tc.modify(observed)
			}
			assert.Equal(t, shouldDeleteHighAvailabilityConfigMaps(observed), tc.want)
		})
	}
}
