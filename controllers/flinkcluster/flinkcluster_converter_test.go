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
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	v1beta1 "github.com/spotify/flink-on-k8s-operator/apis/flinkcluster/v1beta1"
	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

// Defaults used in the upcoming tests
var (
	controller                         = true
	blockOwnerDeletion                 = false
	parallelism        int32           = 2
	jmRPCPort          int32           = 6123
	jmBlobPort         int32           = 6124
	jmQueryPort        int32           = 6125
	jmUIPort           int32           = 8081
	useTLS                             = true
	tmDataPort         int32           = 6121
	tmRPCPort          int32           = 6122
	tmQueryPort        int32           = 6125
	replicas           int32           = 42
	tolerationSeconds  int64           = 30
	restartPolicy                      = v1beta1.JobRestartPolicyFromSavepointOnFailure
	className                          = "org.apache.flink.examples.java.wordcount.WordCount"
	serviceAccount                     = "default"
	jarFile                            = "/cache/my-job.jar"
	hostFormat                         = "{{$clusterName}}.example.com"
	memoryOffHeapRatio int32           = 25
	memoryOffHeapMin                   = resource.MustParse("600M")
	memoryProcessRatio int32           = 80
	jobMode            v1beta1.JobMode = v1beta1.JobModeDetached
	jobBackoffLimit    int32           = 0
	ingressPathType                    = networkingv1.PathTypePrefix
	storageClassName                   = "default-class"
	jmReadinessProbe                   = corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(jmRPCPort)),
			},
		},
		TimeoutSeconds:      10,
		InitialDelaySeconds: 5,
		PeriodSeconds:       5,
		FailureThreshold:    60,
	}
	jmLivenessProbe = corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(jmRPCPort)),
			},
		},
		TimeoutSeconds:      10,
		InitialDelaySeconds: 5,
		PeriodSeconds:       60,
		FailureThreshold:    5,
	}
	tmReadinessProbe = corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(tmRPCPort)),
			},
		},
		TimeoutSeconds:      10,
		InitialDelaySeconds: 5,
		PeriodSeconds:       5,
		FailureThreshold:    60,
	}
	tmLivenessProbe = corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt(int(tmRPCPort)),
			},
		},
		TimeoutSeconds:      10,
		InitialDelaySeconds: 5,
		PeriodSeconds:       60,
		FailureThreshold:    5,
	}
	tolerations = []corev1.Toleration{
		{
			Key:               "toleration-key",
			Effect:            "toleration-effect",
			Operator:          "toleration-operator",
			TolerationSeconds: &tolerationSeconds,
			Value:             "toleration-value",
		},
		{
			Key:               "toleration-key2",
			Effect:            "toleration-effect2",
			Operator:          "toleration-operator2",
			TolerationSeconds: &tolerationSeconds,
			Value:             "toleration-value2",
		},
	}
	hostAliases = []corev1.HostAlias{
		{
			IP: "127.0.0.1",
			Hostnames: []string{
				"test-localhost-alias1",
				"test-localhost-alias2",
			},
		},
	}
	userAndGroupId  int64 = 9999
	securityContext       = corev1.PodSecurityContext{
		RunAsUser:  &userAndGroupId,
		RunAsGroup: &userAndGroupId,
	}
)

func getDummyFlinkCluster() *v1beta1.FlinkCluster {
	return &v1beta1.FlinkCluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "FlinkCluster",
			APIVersion: "flinkoperator.k8s.io/v1beta1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			Image:              v1beta1.ImageSpec{Name: "flink:1.8.1"},
			ServiceAccountName: &serviceAccount,
			Job: &v1beta1.JobSpec{
				Args:        []string{"--input", "./README.txt"},
				ClassName:   &className,
				JarFile:     &jarFile,
				Parallelism: &parallelism,
				Resources: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
				Mode:          &jobMode,
				RestartPolicy: &restartPolicy,
				Volumes: []corev1.Volume{
					{
						Name: "cache-volume",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "cache-volume", MountPath: "/cache"},
				},
				InitContainers: []corev1.Container{
					{
						Name:    "gcs-downloader",
						Image:   "google/cloud-sdk",
						Command: []string{"gsutil"},
						Args: []string{
							"cp", "gs://my-bucket/my-job.jar", "/cache/my-job.jar",
						},
					},
				},
				PodAnnotations: map[string]string{
					"example.com": "example",
				},
				SecurityContext: &securityContext,
				HostAliases:     hostAliases,
			},
			JobManager: &v1beta1.JobManagerSpec{
				AccessScope: v1beta1.AccessScopeVPC,
				Ingress: &v1beta1.JobManagerIngressSpec{
					HostFormat: &hostFormat,
					Annotations: map[string]string{
						"kubernetes.io/ingress.class":                "nginx",
						"certmanager.k8s.io/cluster-issuer":          "letsencrypt-stg",
						"nginx.ingress.kubernetes.io/rewrite-target": "/",
					},
					UseTLS: &useTLS,
				},
				Ports: v1beta1.JobManagerPorts{
					RPC:   &jmRPCPort,
					Blob:  &jmBlobPort,
					Query: &jmQueryPort,
					UI:    &jmUIPort,
				},
				LivenessProbe:  &jmLivenessProbe,
				ReadinessProbe: &jmReadinessProbe,
				Resources: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
				Tolerations:        tolerations,
				HostAliases:        hostAliases,
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
				MemoryProcessRatio: &memoryProcessRatio,
				PodAnnotations: map[string]string{
					"example.com": "example",
				},
				SecurityContext: &securityContext,
			},
			TaskManager: &v1beta1.TaskManagerSpec{
				DeploymentType: v1beta1.DeploymentTypeStatefulSet,
				Replicas:       &replicas,
				Ports: v1beta1.TaskManagerPorts{
					Data:  &tmDataPort,
					RPC:   &tmRPCPort,
					Query: &tmQueryPort,
				},
				Resources: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				LivenessProbe:      &tmLivenessProbe,
				ReadinessProbe:     &tmReadinessProbe,
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
				MemoryProcessRatio: &memoryProcessRatio,
				Sidecars:           []corev1.Container{{Name: "sidecar", Image: "alpine"}},
				Volumes: []corev1.Volume{
					{
						Name: "cache-volume",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "cache-volume", MountPath: "/cache"},
				},
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pvc-test",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion:         "flinkoperator.k8s.io/v1beta1",
									Kind:               "FlinkCluster",
									Name:               "fjc",
									Controller:         &controller,
									BlockOwnerDeletion: &blockOwnerDeletion,
								},
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceStorage: resource.MustParse("100Gi"),
								},
							},
							StorageClassName: &storageClassName,
						},
					},
				},
				Tolerations: tolerations,
				HostAliases: hostAliases,
				PodAnnotations: map[string]string{
					"example.com": "example",
				},
				SecurityContext: &securityContext,
			},
			EnvVars: []corev1.EnvVar{{Name: "FOO", Value: "abc"}},
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "foomap",
				}}}},
			HadoopConfig: &v1beta1.HadoopConfig{
				ConfigMapName: "hadoop-configmap",
				MountPath:     "/etc/hadoop/conf",
			},
			GCPConfig: &v1beta1.GCPConfig{
				ServiceAccount: &v1beta1.GCPServiceAccount{
					SecretName: "gcp-service-account-secret",
					KeyFile:    "gcp_service_account_key.json",
					MountPath:  "/etc/gcp_service_account/",
				},
			},
			LogConfig: map[string]string{
				"extra-file.txt":           "hello!",
				"log4j-console.properties": "foo",
				"logback-console.xml":      "bar",
				"log4j-cli.properties":     "baz",
			},
		},
		Status: v1beta1.FlinkClusterStatus{
			Revision: v1beta1.RevisionStatus{NextRevision: "fjc-85dc8f749-1"},
		},
	}
}

func getObservedClusterState() *ObservedClusterState {
	return &ObservedClusterState{
		cluster: getDummyFlinkCluster(),
	}
}

func TestGetDesiredClusterState(t *testing.T) {

	// Setup.
	var observed = getObservedClusterState()

	// Run.
	var desiredState = getDesiredClusterState(observed)

	// Verify.

	// JmStatefulSet
	var expectedDesiredJmStatefulSet = appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-jobmanager",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				"component":       "jobmanager",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":       "flink",
					"cluster":   "fjc",
					"component": "jobmanager",
				},
			},
			ServiceName: "fjc-jobmanager",
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":       "flink",
						"cluster":   "fjc",
						"component": "jobmanager",
					},
					Annotations: map[string]string{
						"example.com": "example",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: make([]corev1.Container, 0),
					Containers: []corev1.Container{
						{
							Name:  "jobmanager",
							Image: "flink:1.8.1",
							Args:  []string{"jobmanager"},
							Ports: []corev1.ContainerPort{
								{Name: "rpc", ContainerPort: jmRPCPort},
								{Name: "blob", ContainerPort: jmBlobPort},
								{Name: "query", ContainerPort: jmQueryPort},
								{Name: "ui", ContainerPort: jmUIPort},
							},
							LivenessProbe:  &jmLivenessProbe,
							ReadinessProbe: &jmReadinessProbe,
							Env: []corev1.EnvVar{
								{
									Name:  "FOO",
									Value: "abc",
								},
								{Name: "HADOOP_CONF_DIR", Value: "/etc/hadoop/conf"},
								{
									Name:  "GOOGLE_APPLICATION_CREDENTIALS",
									Value: "/etc/gcp_service_account/gcp_service_account_key.json",
								},
							},
							EnvFrom: []corev1.EnvFromSource{
								{
									ConfigMapRef: &corev1.ConfigMapEnvSource{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "foomap",
										},
									},
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
								Limits: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "flink-config-volume",
									MountPath: "/opt/flink/conf",
								},
								{
									Name:      "hadoop-config-volume",
									MountPath: "/etc/hadoop/conf",
									ReadOnly:  true,
								},
								{
									Name:      "gcp-service-account-volume",
									MountPath: "/etc/gcp_service_account/",
									ReadOnly:  true,
								},
							},
							Lifecycle: &corev1.Lifecycle{
								PreStop: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sleep", strconv.Itoa(preStopSleepSeconds)},
									},
								},
							},
						},
					},
					TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
					Tolerations:                   tolerations,
					HostAliases:                   hostAliases,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:  &userAndGroupId,
						RunAsGroup: &userAndGroupId,
					},
					ServiceAccountName: serviceAccount,
					Volumes: []corev1.Volume{
						{
							Name: "flink-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "fjc-configmap",
									},
								},
							},
						},
						{
							Name: "hadoop-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "hadoop-configmap",
									},
								},
							},
						},
						{
							Name: "gcp-service-account-volume",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "gcp-service-account-secret",
								},
							},
						},
					},
				},
			},
		},
	}

	assert.Assert(t, desiredState.JmStatefulSet != nil)
	assert.DeepEqual(
		t,
		*desiredState.JmStatefulSet,
		expectedDesiredJmStatefulSet,
		cmpopts.IgnoreUnexported(resource.Quantity{}))

	// JmService
	var expectedDesiredJmService = corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-jobmanager",
			Namespace: "default",
			Labels: map[string]string{
				RevisionNameLabel: "fjc-85dc8f749",
				"app":             "flink",
				"cluster":         "fjc",
				"component":       "jobmanager",
			},
			Annotations: map[string]string{
				"networking.gke.io/load-balancer-type":                         "Internal",
				"networking.gke.io/internal-load-balancer-allow-global-access": "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: corev1.ServiceSpec{
			Type: "LoadBalancer",
			Selector: map[string]string{
				"app":       "flink",
				"cluster":   "fjc",
				"component": "jobmanager",
			},
			Ports: []corev1.ServicePort{
				{Name: "rpc", Port: 6123, TargetPort: intstr.FromString("rpc")},
				{Name: "blob", Port: 6124, TargetPort: intstr.FromString("blob")},
				{Name: "query", Port: 6125, TargetPort: intstr.FromString("query")},
				{Name: "ui", Port: 8081, TargetPort: intstr.FromString("ui")},
			},
		},
	}
	assert.Assert(t, desiredState.JmService != nil)
	assert.DeepEqual(
		t,
		*desiredState.JmService,
		expectedDesiredJmService)

	// JmIngress
	var expectedDesiredJmIngress = networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-jobmanager",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				"component":       "jobmanager",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			Annotations: map[string]string{
				"kubernetes.io/ingress.class":                "nginx",
				"certmanager.k8s.io/cluster-issuer":          "letsencrypt-stg",
				"nginx.ingress.kubernetes.io/rewrite-target": "/",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{
				Host: "fjc.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     "/",
							PathType: &ingressPathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "fjc-jobmanager",
									Port: networkingv1.ServiceBackendPort{
										Name: "ui",
									},
								},
							}},
						}},
				},
			}},
			TLS: []networkingv1.IngressTLS{{
				Hosts: []string{"fjc.example.com"},
			}},
		},
	}

	assert.Assert(t, desiredState.JmIngress != nil)
	assert.DeepEqual(
		t,
		*desiredState.JmIngress,
		expectedDesiredJmIngress)

	// TmStatefulSet
	var expectedDesiredTmStatefulSet = appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-taskmanager",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				"component":       "taskmanager",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:            &replicas,
			ServiceName:         "fjc-taskmanager",
			PodManagementPolicy: "Parallel",
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":       "flink",
					"cluster":   "fjc",
					"component": "taskmanager",
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pvc-test",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "flinkoperator.k8s.io/v1beta1",
								Kind:               "FlinkCluster",
								Name:               "fjc",
								Controller:         &controller,
								BlockOwnerDeletion: &blockOwnerDeletion,
							},
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceStorage: resource.MustParse("100Gi"),
							},
						},
						StorageClassName: &storageClassName,
					},
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":       "flink",
						"cluster":   "fjc",
						"component": "taskmanager",
					},
					Annotations: map[string]string{
						"example.com": "example",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: make([]corev1.Container, 0),
					Containers: []corev1.Container{
						{
							Name:  "taskmanager",
							Image: "flink:1.8.1",
							Args:  []string{"taskmanager"},
							Ports: []corev1.ContainerPort{
								{Name: "data", ContainerPort: 6121},
								{Name: "rpc", ContainerPort: 6122},
								{Name: "query", ContainerPort: 6125},
							},
							LivenessProbe:  &tmLivenessProbe,
							ReadinessProbe: &tmReadinessProbe,
							Env: []corev1.EnvVar{
								{
									Name:  "FOO",
									Value: "abc",
								},
								{Name: "HADOOP_CONF_DIR", Value: "/etc/hadoop/conf"},
								{
									Name:  "GOOGLE_APPLICATION_CREDENTIALS",
									Value: "/etc/gcp_service_account/gcp_service_account_key.json",
								},
							},
							EnvFrom: []corev1.EnvFromSource{
								{
									ConfigMapRef: &corev1.ConfigMapEnvSource{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "foomap",
										},
									},
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "cache-volume", MountPath: "/cache"},
								{Name: "flink-config-volume", MountPath: "/opt/flink/conf"},
								{
									Name:      "hadoop-config-volume",
									MountPath: "/etc/hadoop/conf",
									ReadOnly:  true,
								},
								{
									Name:      "gcp-service-account-volume",
									MountPath: "/etc/gcp_service_account/",
									ReadOnly:  true,
								},
							},
							Lifecycle: &corev1.Lifecycle{
								PreStop: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sleep", strconv.Itoa(preStopSleepSeconds)},
									},
								},
							},
						},
						{Name: "sidecar", Image: "alpine"},
					},
					Volumes: []corev1.Volume{
						{
							Name: "cache-volume",
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
						{
							Name: "flink-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "fjc-configmap",
									},
								},
							},
						},
						{
							Name: "hadoop-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "hadoop-configmap",
									},
								},
							},
						},
						{
							Name: "gcp-service-account-volume",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "gcp-service-account-secret",
								},
							},
						},
					},
					TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
					Tolerations:                   tolerations,
					HostAliases:                   hostAliases,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:  &userAndGroupId,
						RunAsGroup: &userAndGroupId,
					},
					ServiceAccountName: serviceAccount,
				},
			},
		},
	}

	assert.Assert(t, desiredState.TmStatefulSet != nil)
	assert.DeepEqual(
		t,
		*desiredState.TmStatefulSet,
		expectedDesiredTmStatefulSet,
		cmpopts.IgnoreUnexported(resource.Quantity{}))

	// Job
	var expectedDesiredJob = batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-job-submitter",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":                                "flink",
						"cluster":                            "fjc",
						"flinkoperator.k8s.io/revision-name": "fjc-85dc8f749",
					},
					Annotations: map[string]string{
						"example.com": "example",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{
							Name:    "gcs-downloader",
							Image:   "google/cloud-sdk",
							Command: []string{"gsutil"},
							Args: []string{
								"cp", "gs://my-bucket/my-job.jar", "/cache/my-job.jar",
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "cache-volume", MountPath: "/cache"},
								{
									Name:      "flink-config-volume",
									MountPath: "/opt/flink-operator/submit-job.sh",
									SubPath:   "submit-job.sh",
								},
								{Name: "flink-config-volume", MountPath: "/opt/flink/conf"},
								{Name: "hadoop-config-volume", ReadOnly: true, MountPath: "/etc/hadoop/conf"},
								{Name: "gcp-service-account-volume", ReadOnly: true, MountPath: "/etc/gcp_service_account/"},
							},
							Env: []corev1.EnvVar{
								{Name: "FLINK_JM_ADDR", Value: "fjc-jobmanager:8081"},
								{Name: "FOO", Value: "abc"},
								{Name: "HADOOP_CONF_DIR", Value: "/etc/hadoop/conf"},
								{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/etc/gcp_service_account/gcp_service_account_key.json"},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:  "main",
							Image: "flink:1.8.1",
							Args: []string{
								"bash",
								"/opt/flink-operator/submit-job.sh",
								"--jobmanager",
								"fjc-jobmanager:8081",
								"--class",
								"org.apache.flink.examples.java.wordcount.WordCount",
								"--parallelism",
								"2",
								"--detached",
								"/cache/my-job.jar",
								"--input",
								"./README.txt",
							},
							Env: []corev1.EnvVar{
								{Name: "FLINK_JM_ADDR", Value: "fjc-jobmanager:8081"},
								{Name: "FOO", Value: "abc"},
								{Name: "HADOOP_CONF_DIR", Value: "/etc/hadoop/conf"},
								{
									Name:  "GOOGLE_APPLICATION_CREDENTIALS",
									Value: "/etc/gcp_service_account/gcp_service_account_key.json",
								},
							},
							EnvFrom: []corev1.EnvFromSource{
								{
									ConfigMapRef: &corev1.ConfigMapEnvSource{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "foomap",
										},
									},
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
								Limits: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "cache-volume", MountPath: "/cache"},
								{
									Name:      "flink-config-volume",
									MountPath: "/opt/flink-operator/submit-job.sh",
									SubPath:   "submit-job.sh",
								},
								{
									Name:      "flink-config-volume",
									MountPath: "/opt/flink/conf",
								},
								{
									Name:      "hadoop-config-volume",
									MountPath: "/etc/hadoop/conf",
									ReadOnly:  true,
								},
								{
									Name:      "gcp-service-account-volume",
									MountPath: "/etc/gcp_service_account/",
									ReadOnly:  true,
								},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
					Volumes: []corev1.Volume{
						{
							Name: "cache-volume",
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
						{
							Name: "flink-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "fjc-configmap",
									},
								},
							},
						},
						{
							Name: "hadoop-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "hadoop-configmap",
									},
								},
							},
						},
						{
							Name: "gcp-service-account-volume",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "gcp-service-account-secret",
								},
							},
						},
					},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:  &userAndGroupId,
						RunAsGroup: &userAndGroupId,
					},
					HostAliases:        hostAliases,
					ServiceAccountName: serviceAccount,
				},
			},
			BackoffLimit: &jobBackoffLimit,
		},
	}

	assert.Assert(t, desiredState.Job != nil)
	assert.DeepEqual(
		t,
		*desiredState.Job,
		expectedDesiredJob)

	// ConfigMap
	var flinkConfYaml = `blob.server.port: 6124
jobmanager.rpc.address: fjc-jobmanager
jobmanager.rpc.port: 6123
query.server.port: 6125
rest.port: 8081
taskmanager.heap.size: 452m
taskmanager.numberOfTaskSlots: 1
taskmanager.rpc.port: 6122
`
	var expectedConfigMap = corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-configmap",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Data: map[string]string{
			"flink-conf.yaml":          flinkConfYaml,
			"extra-file.txt":           "hello!",
			"log4j-console.properties": "foo",
			"log4j-cli.properties":     "baz",
			"logback-console.xml":      "bar",
			"submit-job.sh":            submitJobScript,
		},
	}
	assert.Assert(t, desiredState.ConfigMap != nil)
	assert.DeepEqual(
		t,
		*desiredState.ConfigMap,
		expectedConfigMap)
}

func TestTmDeploymentTypeDeployment(t *testing.T) {
	var observed = getObservedClusterState()
	observed.cluster.Spec.TaskManager.DeploymentType = v1beta1.DeploymentTypeDeployment

	var desired = getDesiredClusterState(observed)

	assert.Assert(t, desired.TmStatefulSet == nil)

	var expectedDesiredTmDeployment = appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fjc-taskmanager",
			Namespace: "default",
			Labels: map[string]string{
				"app":             "flink",
				"cluster":         "fjc",
				"component":       "taskmanager",
				RevisionNameLabel: "fjc-85dc8f749",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "flinkoperator.k8s.io/v1beta1",
					Kind:               "FlinkCluster",
					Name:               "fjc",
					Controller:         &controller,
					BlockOwnerDeletion: &blockOwnerDeletion,
				},
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":       "flink",
					"cluster":   "fjc",
					"component": "taskmanager",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":       "flink",
						"cluster":   "fjc",
						"component": "taskmanager",
					},
					Annotations: map[string]string{
						"example.com": "example",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: make([]corev1.Container, 0),
					Containers: []corev1.Container{
						{
							Name:  "taskmanager",
							Image: "flink:1.8.1",
							Args:  []string{"taskmanager"},
							Ports: []corev1.ContainerPort{
								{Name: "data", ContainerPort: 6121},
								{Name: "rpc", ContainerPort: 6122},
								{Name: "query", ContainerPort: 6125},
							},
							LivenessProbe:  &tmLivenessProbe,
							ReadinessProbe: &tmReadinessProbe,
							Env: []corev1.EnvVar{
								{
									Name:  "FOO",
									Value: "abc",
								},
								{Name: "HADOOP_CONF_DIR", Value: "/etc/hadoop/conf"},
								{
									Name:  "GOOGLE_APPLICATION_CREDENTIALS",
									Value: "/etc/gcp_service_account/gcp_service_account_key.json",
								},
							},
							EnvFrom: []corev1.EnvFromSource{
								{
									ConfigMapRef: &corev1.ConfigMapEnvSource{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "foomap",
										},
									},
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "cache-volume", MountPath: "/cache"},
								{Name: "flink-config-volume", MountPath: "/opt/flink/conf"},
								{
									Name:      "hadoop-config-volume",
									MountPath: "/etc/hadoop/conf",
									ReadOnly:  true,
								},
								{
									Name:      "gcp-service-account-volume",
									MountPath: "/etc/gcp_service_account/",
									ReadOnly:  true,
								},
							},
							Lifecycle: &corev1.Lifecycle{
								PreStop: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sleep", strconv.Itoa(preStopSleepSeconds)},
									},
								},
							},
						},
						{Name: "sidecar", Image: "alpine"},
					},
					Volumes: []corev1.Volume{
						{
							Name: "cache-volume",
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
						{
							Name: "flink-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "fjc-configmap",
									},
								},
							},
						},
						{
							Name: "hadoop-config-volume",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "hadoop-configmap",
									},
								},
							},
						},
						{
							Name: "gcp-service-account-volume",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "gcp-service-account-secret",
								},
							},
						},
						{
							Name: "pvc-test",
							VolumeSource: corev1.VolumeSource{
								Ephemeral: &corev1.EphemeralVolumeSource{
									VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
										ObjectMeta: metav1.ObjectMeta{
											Labels: map[string]string{
												"app":       "flink",
												"cluster":   "fjc",
												"component": "taskmanager",
											},
										},
										Spec: corev1.PersistentVolumeClaimSpec{
											AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
											Resources: corev1.VolumeResourceRequirements{
												Requests: map[corev1.ResourceName]resource.Quantity{
													corev1.ResourceStorage: resource.MustParse("100Gi"),
												},
											},
											StorageClassName: &storageClassName,
										},
									},
								},
							},
						},
					},
					TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
					Tolerations:                   tolerations,
					HostAliases:                   hostAliases,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:  &userAndGroupId,
						RunAsGroup: &userAndGroupId,
					},
					ServiceAccountName: serviceAccount,
				},
			},
		},
	}

	assert.Assert(t, desired.TmDeployment != nil)
	assert.DeepEqual(
		t,
		*desired.TmDeployment,
		expectedDesiredTmDeployment,
		cmpopts.IgnoreUnexported(resource.Quantity{}))
}

func TestSecurityContext(t *testing.T) {
	var jmRPCPort int32 = 6123
	var jmBlobPort int32 = 6124
	var jmQueryPort int32 = 6125
	var jmUIPort int32 = 8081
	var tmDataPort int32 = 6121
	var tmRPCPort int32 = 6122
	var tmQueryPort int32 = 6125
	var tmReplicas int32 = v1beta1.DefaultTaskManagerReplicas

	var userAndGroupId int64 = 9999
	var securityContext = corev1.PodSecurityContext{
		RunAsUser:  &userAndGroupId,
		RunAsGroup: &userAndGroupId,
	}
	var jobMode = v1beta1.JobModeDetached

	// Provided security context
	var observed = &ObservedClusterState{
		cluster: &v1beta1.FlinkCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fjc",
				Namespace: "default",
			},
			Spec: v1beta1.FlinkClusterSpec{
				Job: &v1beta1.JobSpec{
					Mode:            &jobMode,
					SecurityContext: &securityContext,
				},
				JobManager: &v1beta1.JobManagerSpec{
					AccessScope: v1beta1.AccessScopeVPC,
					Ports: v1beta1.JobManagerPorts{
						RPC:   &jmRPCPort,
						Blob:  &jmBlobPort,
						Query: &jmQueryPort,
						UI:    &jmUIPort,
					},
					SecurityContext: &securityContext,
				},
				TaskManager: &v1beta1.TaskManagerSpec{
					Replicas:       &tmReplicas,
					DeploymentType: v1beta1.DeploymentTypeStatefulSet,
					Ports: v1beta1.TaskManagerPorts{
						Data:  &tmDataPort,
						RPC:   &tmRPCPort,
						Query: &tmQueryPort,
					},
					SecurityContext: &securityContext,
				},
			},
			Status: v1beta1.FlinkClusterStatus{
				Revision: v1beta1.RevisionStatus{NextRevision: "fjc-85dc8f749-1"},
			},
		},
	}

	var desired = getDesiredClusterState(observed)

	assert.DeepEqual(t, desired.Job.Spec.Template.Spec.SecurityContext, &securityContext)
	assert.DeepEqual(t, desired.JmStatefulSet.Spec.Template.Spec.SecurityContext, &securityContext)
	assert.DeepEqual(t, desired.TmStatefulSet.Spec.Template.Spec.SecurityContext, &securityContext)

	// No security context
	var observed2 = &ObservedClusterState{
		cluster: &v1beta1.FlinkCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fjc",
				Namespace: "default",
			},
			Spec: v1beta1.FlinkClusterSpec{
				Job: &v1beta1.JobSpec{Mode: &jobMode},
				JobManager: &v1beta1.JobManagerSpec{
					AccessScope: v1beta1.AccessScopeVPC,
					Ports: v1beta1.JobManagerPorts{
						RPC:   &jmRPCPort,
						Blob:  &jmBlobPort,
						Query: &jmQueryPort,
						UI:    &jmUIPort,
					},
				},
				TaskManager: &v1beta1.TaskManagerSpec{
					Replicas:       &tmReplicas,
					DeploymentType: v1beta1.DeploymentTypeStatefulSet,
					Ports: v1beta1.TaskManagerPorts{
						Data:  &tmDataPort,
						RPC:   &tmRPCPort,
						Query: &tmQueryPort,
					},
				},
			},
			Status: v1beta1.FlinkClusterStatus{
				Revision: v1beta1.RevisionStatus{NextRevision: "fjc-85dc8f749-1"},
			},
		},
	}

	var desired2 = getDesiredClusterState(observed2)

	assert.Assert(t, desired2.Job.Spec.Template.Spec.SecurityContext == nil)
	assert.Assert(t, desired2.JmStatefulSet.Spec.Template.Spec.SecurityContext == nil)
	assert.Assert(t, desired2.TmStatefulSet.Spec.Template.Spec.SecurityContext == nil)
}

func TestLifecycleDefaultsWhenNotSet(t *testing.T) {
	// Given: a FlinkCluster with JobManager/TaskManager specs that do not set Lifecycle.
	var observed = newObservedClusterStateForLifecycleTest()

	// When: the desired cluster state is computed.
	var desired = getDesiredClusterState(observed)

	// Then: both containers fall back to the default preStop sleep hook.
	var defaultLifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sleep", strconv.Itoa(preStopSleepSeconds)},
			},
		},
	}
	assert.DeepEqual(t, desired.JmStatefulSet.Spec.Template.Spec.Containers[0].Lifecycle, defaultLifecycle)
	assert.DeepEqual(t, desired.TmStatefulSet.Spec.Template.Spec.Containers[0].Lifecycle, defaultLifecycle)
}

func TestLifecycleUsesExplicitValue(t *testing.T) {
	// Given: a FlinkCluster with JobManager/TaskManager specs that set an explicit Lifecycle.
	var customLifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sleep", "5"},
			},
		},
	}

	var observed = newObservedClusterStateForLifecycleTest()
	observed.cluster.Spec.JobManager.Lifecycle = customLifecycle
	observed.cluster.Spec.TaskManager.Lifecycle = customLifecycle

	// When: the desired cluster state is computed.
	var desired = getDesiredClusterState(observed)

	// Then: both containers use the explicit Lifecycle instead of the default.
	assert.DeepEqual(t, desired.JmStatefulSet.Spec.Template.Spec.Containers[0].Lifecycle, customLifecycle)
	assert.DeepEqual(t, desired.TmStatefulSet.Spec.Template.Spec.Containers[0].Lifecycle, customLifecycle)
}

// newObservedClusterStateForLifecycleTest builds an ObservedClusterState with minimal
// JobManager/TaskManager specs.
func newObservedClusterStateForLifecycleTest() *ObservedClusterState {
	var jmRPCPort int32 = 6123
	var jmBlobPort int32 = 6124
	var jmQueryPort int32 = 6125
	var jmUIPort int32 = 8081
	var tmDataPort int32 = 6121
	var tmRPCPort int32 = 6122
	var tmQueryPort int32 = 6125
	var tmReplicas int32 = v1beta1.DefaultTaskManagerReplicas

	return &ObservedClusterState{
		cluster: &v1beta1.FlinkCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fjc",
				Namespace: "default",
			},
			Spec: v1beta1.FlinkClusterSpec{
				JobManager: &v1beta1.JobManagerSpec{
					AccessScope: v1beta1.AccessScopeVPC,
					Ports: v1beta1.JobManagerPorts{
						RPC:   &jmRPCPort,
						Blob:  &jmBlobPort,
						Query: &jmQueryPort,
						UI:    &jmUIPort,
					},
				},
				TaskManager: &v1beta1.TaskManagerSpec{
					Replicas:       &tmReplicas,
					DeploymentType: v1beta1.DeploymentTypeStatefulSet,
					Ports: v1beta1.TaskManagerPorts{
						Data:  &tmDataPort,
						RPC:   &tmRPCPort,
						Query: &tmQueryPort,
					},
				},
			},
			Status: v1beta1.FlinkClusterStatus{
				Revision: v1beta1.RevisionStatus{NextRevision: "fjc-85dc8f749-1"},
			},
		},
	}
}

func TestCalFlinkHeapSize(t *testing.T) {
	var memoryOffHeapRatio int32 = 25
	var memoryOffHeapMin = resource.MustParse("600M")

	// Case 1: Heap sizes are computed from memoryOffHeapMin or memoryOffHeapRatio
	cluster := &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycluster",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			JobManager: &v1beta1.JobManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
			},
			TaskManager: &v1beta1.TaskManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
			},
		},
	}

	flinkHeapSize := calFlinkHeapSize(cluster)
	expectedFlinkHeapSize := map[string]string{
		"jobmanager.heap.size":  "452m",  // get values calculated with limit - memoryOffHeapMin
		"taskmanager.heap.size": "3072m", // get values calculated with limit - limit * memoryOffHeapRatio / 100
	}
	assert.Assert(t, len(flinkHeapSize) == 2)
	assert.DeepEqual(
		t,
		flinkHeapSize,
		expectedFlinkHeapSize)

	// Case 2: No values when memory limits are missing or insufficient
	cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycluster",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			JobManager: &v1beta1.JobManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
			},
			TaskManager: &v1beta1.TaskManagerSpec{
				MemoryOffHeapRatio: &memoryOffHeapRatio,
				MemoryOffHeapMin:   memoryOffHeapMin,
			},
		},
	}

	flinkHeapSize = calFlinkHeapSize(cluster)
	assert.Assert(t, len(flinkHeapSize) == 0)
}

func TestCalFlinkMemoryProcessSize(t *testing.T) {
	var memoryProcessRatio int32 = 80

	// Case 1: memory size is computed from memoryProcessRatio
	cluster := &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycluster",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			JobManager: &v1beta1.JobManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				MemoryProcessRatio: &memoryProcessRatio,
			},
			TaskManager: &v1beta1.TaskManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
				MemoryProcessRatio: &memoryProcessRatio,
			},
		},
	}

	flinkHeapSize := calFlinkMemoryProcessSize(cluster)
	expectedFlinkHeapSize := map[string]string{
		"jobmanager.memory.process.size":  "820m",
		"taskmanager.memory.process.size": "3277m",
	}
	assert.Assert(t, len(flinkHeapSize) == 2)
	assert.DeepEqual(
		t,
		flinkHeapSize,
		expectedFlinkHeapSize)

	// Case 2: No values when memory limits are missing or insufficient
	cluster = &v1beta1.FlinkCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycluster",
			Namespace: "default",
		},
		Spec: v1beta1.FlinkClusterSpec{
			JobManager: &v1beta1.JobManagerSpec{
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
				MemoryProcessRatio: &memoryProcessRatio,
			},
			TaskManager: &v1beta1.TaskManagerSpec{
				MemoryProcessRatio: &memoryProcessRatio,
			},
		},
	}

	flinkHeapSize = calFlinkMemoryProcessSize(cluster)
	assert.Assert(t, len(flinkHeapSize) == 1)
}

func Test_getLogConf(t *testing.T) {
	type args struct {
		spec v1beta1.FlinkClusterSpec
	}
	tests := []struct {
		name string
		args args
		want map[string]string
	}{
		{
			name: "nil map uses defaults",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: nil}},
			want: map[string]string{
				"log4j-console.properties": DefaultLog4jConfig,
				"log4j-cli.properties":     DefaultLog4jConfig,
				"logback-console.xml":      DefaultLogbackConfig,
			},
		},
		{
			name: "map missing log4j-console.properties uses default",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: map[string]string{
				"logback-console.xml": "xyz",
			}}},
			want: map[string]string{
				"log4j-console.properties": DefaultLog4jConfig,
				"log4j-cli.properties":     DefaultLog4jConfig,
				"logback-console.xml":      "xyz",
			},
		},
		{
			name: "map missing logback-console.xml uses default",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: map[string]string{
				"log4j-console.properties": "xyz",
			}}},
			want: map[string]string{
				"log4j-console.properties": "xyz",
				"log4j-cli.properties":     DefaultLog4jConfig,
				"logback-console.xml":      DefaultLogbackConfig,
			},
		},
		{
			name: "map missing log4j-cli.properties uses default",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: map[string]string{
				"log4j-console.properties": "xyz",
				"logback-console.xml":      "xyz",
			}}},
			want: map[string]string{
				"log4j-console.properties": "xyz",
				"log4j-cli.properties":     DefaultLog4jConfig,
				"logback-console.xml":      "xyz",
			},
		},
		{
			name: "map with all three keys overrides defaults",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: map[string]string{
				"log4j-console.properties": "hello",
				"log4j-cli.properties":     "xyz",
				"logback-console.xml":      "world",
			}}},
			want: map[string]string{
				"log4j-console.properties": "hello",
				"logback-console.xml":      "world",
				"log4j-cli.properties":     "xyz",
			},
		},
		{
			name: "extra keys preserved",
			args: args{v1beta1.FlinkClusterSpec{LogConfig: map[string]string{
				"log4j-console.properties": "abc",
				"file.txt":                 "def",
			}}},
			want: map[string]string{
				"log4j-console.properties": "abc",
				"log4j-cli.properties":     DefaultLog4jConfig,
				"logback-console.xml":      DefaultLogbackConfig,
				"file.txt":                 "def",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getLogConf(tt.args.spec); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getLogConf() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetLogConfDoesNotMutateSpecLogConfig(t *testing.T) {
	original := map[string]string{
		"log4j-console.properties": "user-provided",
	}
	spec := v1beta1.FlinkClusterSpec{LogConfig: original}

	result := getLogConf(spec)
	result["log4j-cli.properties"] = "should not leak"
	result["config.yaml"] = "should not leak"

	want := map[string]string{"log4j-console.properties": "user-provided"}
	if !reflect.DeepEqual(spec.LogConfig, want) {
		t.Errorf("spec.LogConfig was mutated by getLogConf/its caller: got %v, want %v", spec.LogConfig, want)
	}
}

func TestClassPath(t *testing.T) {
	var jmRPCPort int32 = 6123
	var jmBlobPort int32 = 6124
	var jmQueryPort int32 = 6125
	var jmUIPort int32 = 8081
	var tmDataPort int32 = 6121
	var tmRPCPort int32 = 6122
	var tmQueryPort int32 = 6125
	var tmReplicas int32 = v1beta1.DefaultTaskManagerReplicas

	var jobMode = v1beta1.JobModeDetached
	var jarFile = "/cache/my-job.jar"
	var className = "org.apache.flink.examples.java.wordcount.WordCount"
	var parallelism int32 = 3

	// Provided security context
	var observed = &ObservedClusterState{
		cluster: &v1beta1.FlinkCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fjc",
				Namespace: "default",
			},
			Spec: v1beta1.FlinkClusterSpec{
				Job: &v1beta1.JobSpec{
					Mode: &jobMode,
					ClassPath: []string{
						"gs://bucketname/staging/grpc-stub-1.41.1-B66xkeEg13eE_nKyL0lylg.jar",
						"gs://bucketname/staging/better-files_2.12-3.8.0-1q2TM0GQpc7_Sq5wOwjsgw.jar",
						"gs://bucketname/staging/opencsv-2.3-nuurqgB9wymEXlqzwStOaw.jar",
						"gs://bucketname/staging/scio-parquet_2.12-0.11.4-iG_V62XRj-25MYxrNRj-Sg.jar",
						"gs://bucketname/staging/slf4j-jdk14-1.7.33-iTAADCGj87621OCVYpg-8w.jar",
					},
					Args:        []string{"--input", "./README.txt"},
					ClassName:   &className,
					JarFile:     &jarFile,
					Parallelism: &parallelism,
				},
				JobManager: &v1beta1.JobManagerSpec{
					AccessScope: v1beta1.AccessScopeVPC,
					Ports: v1beta1.JobManagerPorts{
						RPC:   &jmRPCPort,
						Blob:  &jmBlobPort,
						Query: &jmQueryPort,
						UI:    &jmUIPort,
					},
				},
				TaskManager: &v1beta1.TaskManagerSpec{
					Replicas: &tmReplicas,
					Ports: v1beta1.TaskManagerPorts{
						Data:  &tmDataPort,
						RPC:   &tmRPCPort,
						Query: &tmQueryPort,
					},
				},
			},
			Status: v1beta1.FlinkClusterStatus{
				Revision: v1beta1.RevisionStatus{NextRevision: "fjc-85dc8f749-1"},
			},
		},
	}

	var desired = getDesiredClusterState(observed)

	expectedArgs := []string{
		"bash", "/opt/flink-operator/submit-job.sh",
		"--jobmanager", "fjc-jobmanager:8081",
		"--class", className,
		"--parallelism", strconv.FormatInt(int64(parallelism), 10),
		"--detached",
		"-C", "gs://bucketname/staging/grpc-stub-1.41.1-B66xkeEg13eE_nKyL0lylg.jar",
		"-C", "gs://bucketname/staging/better-files_2.12-3.8.0-1q2TM0GQpc7_Sq5wOwjsgw.jar",
		"-C", "gs://bucketname/staging/opencsv-2.3-nuurqgB9wymEXlqzwStOaw.jar",
		"-C", "gs://bucketname/staging/scio-parquet_2.12-0.11.4-iG_V62XRj-25MYxrNRj-Sg.jar",
		"-C", "gs://bucketname/staging/slf4j-jdk14-1.7.33-iTAADCGj87621OCVYpg-8w.jar",
		jarFile,
		"--input", "./README.txt",
	}

	args := desired.Job.Spec.Template.Spec.Containers[0].Args

	assert.DeepEqual(t, args, expectedArgs)
}

func TestJmDeploymentTypeDeployment(t *testing.T) {
	var observed = getJobManagerDeploymentObservedClusterState()
	var desired = getDesiredClusterState(observed)

	observed.cluster.Spec.JobManager.DeploymentType = v1beta1.JobManagerDeploymentTypeJob
	var desiredJob = getDesiredClusterState(observed).Job

	assert.Assert(t, desired.Job == nil)
	assert.Assert(t, desired.JmDeployment != nil)
	var deployment = desired.JmDeployment
	assert.Equal(t, deployment.Name, desiredJob.Name)
	assert.DeepEqual(t, deployment.Labels, desiredJob.Labels)
	assert.DeepEqual(t, deployment.OwnerReferences, desiredJob.OwnerReferences)
	assert.Equal(t, *deployment.Spec.Replicas, int32(1))
	assert.Equal(t, deployment.Spec.Strategy.Type, appsv1.RecreateDeploymentStrategyType)
	assert.DeepEqual(t, deployment.Spec.Selector.MatchLabels, map[string]string{
		"app":       "flink",
		"cluster":   "fjc",
		"component": "jobmanager",
	})
	assert.DeepEqual(t, deployment.Spec.Template.ObjectMeta, desiredJob.Spec.Template.ObjectMeta)

	// The pod spec is the same as the JobManager Job's, except that Kubernetes restarts the pod.
	assert.Equal(t, deployment.Spec.Template.Spec.RestartPolicy, corev1.RestartPolicyAlways)
	var jobPodSpec = desiredJob.Spec.Template.Spec.DeepCopy()
	jobPodSpec.RestartPolicy = corev1.RestartPolicyAlways
	assert.DeepEqual(t, deployment.Spec.Template.Spec, *jobPodSpec, cmpopts.IgnoreUnexported(resource.Quantity{}))
}

func TestNewConfigMapEnforcesDeploymentLifecycleSettings(t *testing.T) {
	tests := []struct {
		name       string
		properties map[string]string
	}{
		{
			name: "settings_not_specified",
		},
		{
			name: "settings_already_compatible",
			properties: map[string]string{
				"execution.shutdown-on-application-finish":         "false",
				"execution.submit-failed-job-on-application-error": "true",
			},
		},
		{
			name: "conflicting_settings",
			properties: map[string]string{
				"execution.shutdown-on-application-finish":         "true",
				"execution.submit-failed-job-on-application-error": "false",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var cluster = getJobManagerDeploymentObservedClusterState().cluster
			cluster.Spec.FlinkVersion = "2.3.0"
			cluster.Spec.FlinkProperties = test.properties

			var configMap = newConfigMap(cluster)

			var properties map[string]string
			assert.NilError(t, yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &properties))
			assert.Equal(t, properties["execution.shutdown-on-application-finish"], "false")
			assert.Equal(t, properties["execution.submit-failed-job-on-application-error"], "true")
		})
	}
}

func TestNewConfigMapPreservesJobLifecycleSettings(t *testing.T) {
	for _, workload := range []struct {
		name           string
		deploymentType v1beta1.JobManagerDeploymentType
	}{
		{name: "explicit_job", deploymentType: v1beta1.JobManagerDeploymentTypeJob},
		{name: "default_job"},
	} {
		t.Run(workload.name, func(t *testing.T) {
			var cluster = getJobManagerDeploymentObservedClusterState().cluster
			cluster.Spec.FlinkVersion = "2.3.0"
			cluster.Spec.JobManager.DeploymentType = workload.deploymentType
			cluster.Spec.FlinkProperties = nil

			var configMap = newConfigMap(cluster)

			var properties map[string]string
			assert.NilError(t, yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &properties))
			_, shutdownAdded := properties["execution.shutdown-on-application-finish"]
			_, failedJobReportingAdded := properties["execution.submit-failed-job-on-application-error"]
			assert.Assert(t, !shutdownAdded)
			assert.Assert(t, !failedJobReportingAdded)
		})
	}
}

func TestJmDeploymentTypeLostJobRecoveryTimeout(t *testing.T) {
	var lostTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var observed = getJobManagerDeploymentObservedClusterState()
	observed.cluster.Spec.Job.CleanupPolicy = &v1beta1.CleanupPolicy{AfterJobFails: v1beta1.CleanupActionDeleteCluster}
	observed.cluster.Status.Components.Job = &v1beta1.JobStatus{
		State:          v1beta1.JobStateLost,
		CompletionTime: &metav1.Time{Time: lostTime},
	}
	observed.cluster.Status.Revision.CurrentRevision = observed.cluster.Status.Revision.NextRevision

	// The JobManager Deployment may still recover the lost job, so the cluster is kept.
	observed.observeTime = lostTime.Add(lostJobRecoveryTimeout - time.Second)
	var desired = getDesiredClusterState(observed)
	assert.Equal(t, *desired.JmDeployment.Spec.Replicas, int32(1))
	assert.Assert(t, desired.ConfigMap != nil)
	assert.Assert(t, desired.TmStatefulSet != nil)

	// After the recovery timeout, the cleanup policy for failed jobs applies.
	observed.observeTime = lostTime.Add(lostJobRecoveryTimeout)
	desired = getDesiredClusterState(observed)
	assert.Assert(t, desired.JmDeployment == nil)
	assert.Assert(t, desired.ConfigMap == nil)
	assert.Assert(t, desired.TmStatefulSet == nil)

}

func TestJmJobTypeLostJobCleanupWithoutRecoveryDelay(t *testing.T) {
	var lostTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var observed = getJobManagerDeploymentObservedClusterState()
	observed.cluster.Spec.JobManager.DeploymentType = v1beta1.JobManagerDeploymentTypeJob
	observed.cluster.Spec.Job.CleanupPolicy = &v1beta1.CleanupPolicy{AfterJobFails: v1beta1.CleanupActionDeleteCluster}
	observed.cluster.Status.Components.Job = &v1beta1.JobStatus{
		State:          v1beta1.JobStateLost,
		CompletionTime: &metav1.Time{Time: lostTime},
	}
	observed.cluster.Status.Revision.CurrentRevision = observed.cluster.Status.Revision.NextRevision
	observed.observeTime = lostTime

	var desired = getDesiredClusterState(observed)
	assert.Assert(t, desired.Job == nil)
	assert.Assert(t, desired.ConfigMap == nil)
}

func TestJmDeploymentTypeReplicas(t *testing.T) {
	for _, test := range []struct {
		name             string
		state            v1beta1.JobState
		cleanupAction    v1beta1.CleanupAction
		updateTriggered  bool
		expectedReplicas int32
	}{
		{name: "running job", state: v1beta1.JobStateRunning, cleanupAction: v1beta1.CleanupActionKeepCluster, expectedReplicas: 1},
		{name: "succeeded job kept by the cleanup policy", state: v1beta1.JobStateSucceeded, cleanupAction: v1beta1.CleanupActionKeepCluster},
		{name: "failed job whose TaskManager is deleted", state: v1beta1.JobStateFailed, cleanupAction: v1beta1.CleanupActionDeleteTaskManager},
		{name: "job that failed to deploy", state: v1beta1.JobStateDeployFailed, cleanupAction: v1beta1.CleanupActionKeepCluster},
		{
			name:             "succeeded job being updated",
			state:            v1beta1.JobStateSucceeded,
			cleanupAction:    v1beta1.CleanupActionKeepCluster,
			updateTriggered:  true,
			expectedReplicas: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var observed = getJobManagerDeploymentObservedClusterState()
			observed.cluster.Spec.Job.CleanupPolicy = &v1beta1.CleanupPolicy{
				AfterJobSucceeds: test.cleanupAction,
				AfterJobFails:    test.cleanupAction,
			}
			observed.cluster.Status.Components.Job = &v1beta1.JobStatus{State: test.state}
			if !test.updateTriggered {
				observed.cluster.Status.Revision.CurrentRevision = observed.cluster.Status.Revision.NextRevision
			}

			var desired = getDesiredClusterState(observed)

			assert.Equal(t, *desired.JmDeployment.Spec.Replicas, test.expectedReplicas)
		})
	}
}

func TestJmDeploymentTypeRemovedByDeleteClusterPolicy(t *testing.T) {
	var observed = getJobManagerDeploymentObservedClusterState()
	observed.cluster.Spec.Job.CleanupPolicy = &v1beta1.CleanupPolicy{AfterJobFails: v1beta1.CleanupActionDeleteCluster}
	observed.cluster.Status.Components.Job = &v1beta1.JobStatus{State: v1beta1.JobStateDeployFailed}
	observed.cluster.Status.Revision.CurrentRevision = observed.cluster.Status.Revision.NextRevision

	var desired = getDesiredClusterState(observed)

	assert.Assert(t, desired.JmDeployment == nil)
	assert.Assert(t, desired.ConfigMap == nil)
}

func getJobManagerDeploymentObservedClusterState() *ObservedClusterState {
	var observed = getObservedClusterState()
	var jobMode = v1beta1.JobModeApplication
	var restartPolicy = v1beta1.JobRestartPolicyNever
	observed.cluster.Spec.Job.Mode = &jobMode
	observed.cluster.Spec.Job.RestartPolicy = &restartPolicy
	observed.cluster.Spec.JobManager.DeploymentType = v1beta1.JobManagerDeploymentTypeDeployment
	return observed
}

func TestApplicationModeJarFileArgs(t *testing.T) {
	tests := []struct {
		name         string
		flinkVersion string
		jarFile      *string
		wantJarFlags []string
	}{
		{
			name:         "local path gets local:// prefix and -- terminator on Flink 2.3.0",
			flinkVersion: "2.3.0",
			jarFile:      strPtr("/tmp/jars/job.jar"),
			wantJarFlags: []string{"--jars", "local:///tmp/jars/job.jar", "--"},
		},
		{
			name:         "URI with scheme is preserved on Flink 1.19.0",
			flinkVersion: "1.19.0",
			jarFile:      strPtr("gs://bucket/job.jar"),
			wantJarFlags: []string{"--jars", "gs://bucket/job.jar", "--"},
		},
		{
			name:         "Flink 1.18 omits --jars",
			flinkVersion: "1.18.1",
			jarFile:      strPtr("/tmp/jars/job.jar"),
			wantJarFlags: nil,
		},
		{
			name:         "empty flinkVersion omits --jars",
			flinkVersion: "",
			jarFile:      strPtr("/tmp/jars/job.jar"),
			wantJarFlags: nil,
		},
		{
			name:         "nil jarFile omits --jars",
			flinkVersion: "2.3.0",
			jarFile:      nil,
			wantJarFlags: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			observed := getJobManagerDeploymentObservedClusterState()
			observed.cluster.Spec.FlinkVersion = tc.flinkVersion
			observed.cluster.Spec.Job.JarFile = tc.jarFile
			observed.cluster.Spec.Job.Args = []string{"--job=com.example.Main", "--rate=10"}

			desired := getDesiredClusterState(observed)
			assert.Assert(t, desired.JmDeployment != nil)
			args := desired.JmDeployment.Spec.Template.Spec.Containers[0].Args

			jobId, _ := GenJobId(observed.cluster)
			want := []string{
				"standalone-job",
				"-Dparallelism.default=2",
				"--job-id", jobId,
				"--job-classname", *observed.cluster.Spec.Job.ClassName,
			}
			want = append(want, tc.wantJarFlags...)
			want = append(want, "--job=com.example.Main", "--rate=10")
			assert.DeepEqual(t, args, want)
		})
	}
}

func strPtr(s string) *string {
	return &s
}

func TestSetGCPConfigWithoutServiceAccount(t *testing.T) {
	var podSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}
	var expected = *podSpec.DeepCopy()

	assert.Assert(t, !setGCPConfig(&v1beta1.GCPConfig{}, &podSpec))
	assert.DeepEqual(t, podSpec, expected)
}
