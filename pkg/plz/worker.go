package plz

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	guuid "github.com/google/uuid"
	"github.com/grafana/k6-operator/api/v1alpha1"
	"github.com/grafana/k6-operator/pkg/cloud"
	"github.com/grafana/k6-operator/pkg/resources/containers"
	"github.com/grafana/k6-operator/pkg/testrun"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PLZWorker is an internal representation of PrivateLoadZone, which is regularly
// polling GCk6 and can (in the future) receive async updates of the state through the channel
type PLZWorker struct {
	plz   v1alpha1.PrivateLoadZone
	token string // needed for cloud logs

	poller   *cloud.TestRunPoller
	template *testrun.Template

	k8sClient client.Client
	logger    logr.Logger
}

// NewPLZWorker constructs a PLZWorker, create a template for test runs and creates a poller.
func NewPLZWorker(plz *v1alpha1.PrivateLoadZone, token string, k8sClient client.Client, logger logr.Logger) *PLZWorker {
	w := &PLZWorker{
		plz:       *plz,
		token:     token,
		k8sClient: k8sClient,
		logger:    logger.WithValues("namespace", plz.Namespace, "name", plz.Name),
	}

	w.createTemplate(plz)
	w.poller = cloud.NewTestRunPoller(cloud.ApiURL(cloud.K6CloudHost()), w.token, w.plz.Name, w.logger)

	return w
}

// Register PLZ with the Cloud.
// Regardless of the result, condition PLZRegistered will be set to False.
// Callee is expected to check the returned error and set condition when it's appropriate.
func (w *PLZWorker) Register(ctx context.Context) (string, error) {
	w.plz.UpdateCondition(v1alpha1.PLZRegistered, metav1.ConditionFalse)

	uid := guuid.New().String()
	data := cloud.PLZRegistrationData{
		LoadZoneID: w.plz.Name,
		Resources: cloud.PLZResources{
			CPU:    w.plz.Spec.Resources.Limits.Cpu().String(),
			Memory: w.plz.Spec.Resources.Limits.Memory().String(),
		},
		LZConfig: cloud.LZConfig{
			RunnerImage: w.plz.Spec.Image,
		},
		UID: uid,
	}

	if err := cloud.RegisterPLZ(w.poller.Client, data); err != nil {
		w.logger.Error(err, fmt.Sprintf("Failed to register PLZ %s.", w.plz.Name))
		return "", err
	}

	w.logger.Info(fmt.Sprintf("Registered PLZ %s.", w.plz.Name))

	w.logger.Info(fmt.Sprintf("PLZ %s is registered with k6 Cloud.", w.plz.Name))

	return uid, nil
}

// Deregister PLZ with the Cloud.
func (w *PLZWorker) Deregister(ctx context.Context) {
	// Since resource is being deleted, there isn't much to do about
	// deregistration error here.
	if err := cloud.DeRegisterPLZ(w.poller.Client, w.plz.Name); err != nil {
		w.logger.Error(err, fmt.Sprintf("Failed to de-register PLZ %s.", w.plz.Name))
	} else {
		w.logger.Info(fmt.Sprintf("De-registered PLZ %s.", w.plz.Name))
	}

	w.logger.Info(fmt.Sprintf("PLZ %s is deregistered with k6 Cloud.", w.plz.Name))
}

// StartFactory starts a poller and starts to watch the channel for new test runs.
func (w *PLZWorker) StartFactory() {
	if w.poller != nil && !w.poller.IsPolling() {
		w.poller.Start()
		ctx := w.poller.Context()
		go func() {
			w.logger.Info("Started factory for PLZ test runs.")

			// poller closes the channel and cancels context on Stop()
			for testRunId := range w.poller.GetTestRuns() {
				w.handle(ctx, testRunId)
			}
		}()
		w.logger.Info("Started polling k6 Cloud for new test runs.")
	}
}

// StopFactory stops the poller
func (w *PLZWorker) StopFactory() {
	if w.poller != nil {
		w.poller.Stop()
	}
}

// createTemplate creates a default template, applicable for all PLZ test runs.
// The only fields set here are the ones common to all PLZ test runs.
func (w *PLZWorker) createTemplate(plz *v1alpha1.PrivateLoadZone) {
	volume := corev1.Volume{
		Name: "archive-volume",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	volumeMount := corev1.VolumeMount{
		Name:      "archive-volume",
		MountPath: "/test",
	}

	w.template = &testrun.Template{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: plz.Namespace,
		},
		Spec: v1alpha1.TestRunSpec{
			Runner: v1alpha1.Pod{
				ImagePullSecrets:   plz.Spec.ImagePullSecrets,
				ServiceAccountName: plz.Spec.ServiceAccountName,
				NodeSelector:       plz.Spec.NodeSelector,
				Resources:          plz.Spec.Resources,
				Volumes: []corev1.Volume{
					volume,
				},
				VolumeMounts: []corev1.VolumeMount{
					volumeMount,
				},
				EnvFrom:     plz.Spec.Config.ToEnvFromSource(),
				Tolerations: plz.Spec.PodTemplate.Spec.Tolerations,
				Metadata: v1alpha1.PodMetadata{
					Annotations: plz.Spec.PodTemplate.Annotations,
					Labels:      plz.Spec.PodTemplate.Labels,
				},
			},
			// PLZ test runs keep using the starter Pod for now: the built-in
			// starter hasn't been verified with PLZ yet.
			Starter: &v1alpha1.Pod{
				ServiceAccountName: plz.Spec.ServiceAccountName,
				NodeSelector:       plz.Spec.NodeSelector,
				ImagePullSecrets:   plz.Spec.ImagePullSecrets,
				Tolerations:        plz.Spec.PodTemplate.Spec.Tolerations,
				Metadata: v1alpha1.PodMetadata{
					Annotations: plz.Spec.PodTemplate.Annotations,
					Labels:      plz.Spec.PodTemplate.Labels,
				},
			},
			Script: v1alpha1.K6Script{
				LocalFile: "/test/archive.tar",
			},
			Separate: false,
			Cleanup:  v1alpha1.Cleanup("post"),

			Token: plz.Spec.Token,
		},
	}

	// There are no checks going on for PodTemplate's Containers yet, so a small workaround.
	// This should be simplified, once TestRun supports PodTemplate too.
	if len(plz.Spec.PodTemplate.Spec.Containers) > 0 && plz.Spec.PodTemplate.Spec.Containers[0].SecurityContext != nil {
		w.template.Spec.Runner.ContainerSecurityContext = *plz.Spec.PodTemplate.Spec.Containers[0].SecurityContext
		w.template.Spec.Starter.ContainerSecurityContext = *plz.Spec.PodTemplate.Spec.Containers[0].SecurityContext
	}

	if plz.Spec.PodTemplate.Spec.SecurityContext != nil {
		w.template.Spec.Runner.SecurityContext = *plz.Spec.PodTemplate.Spec.SecurityContext
		w.template.Spec.Starter.SecurityContext = *plz.Spec.PodTemplate.Spec.SecurityContext
	}
}

// the --log-output argument of PLZ runners
const plzLogOutputFormat = `--log-output=%s,label.lz=%s,label.test_run_id=%s,header.Authorization=Token $(K6_CLOUD_TOKEN)`

// plzk6Args builds the exact argv the worker is expected to produce.
func plzk6Args(plzName string, testRunID string, trData *cloud.TestRunData) []string {
	args := []string{"--out", "cloud"}
	args = append(args, trData.TagArgs...)
	args = append(args, "--no-thresholds")
	args = append(args, fmt.Sprintf(plzLogOutputFormat, trData.LogOutput(), plzName, testRunID))
	args = append(args, trData.EnvArgs...)
	args = append(args, fmt.Sprintf("--include-system-env-vars=%t", trData.IncludeSystemEnvVars))
	if !trData.IncludeSystemEnvVars {
		// internal usage; currently PLZ users receive true for system env vars
		args = append(args, "--verbose", "--summary-mode=disabled")
	}

	return args
}

// complete modifies tr with data from trData, which is specific for this test run.
func (w *PLZWorker) complete(tr *v1alpha1.TestRun, trData *cloud.TestRunData) {
	tr.Name = testrun.PLZTestName(trData.TestRunID())

	initContainer := containers.NewS3InitContainer(
		trData.ArchiveURL,
		"ghcr.io/grafana/k6-operator:latest-starter",
		tr.Spec.Runner.VolumeMounts[0],
	)

	tr.Spec.Runner.Image = trData.RunnerImage
	tr.Spec.Runner.InitContainers = []v1alpha1.InitContainer{
		initContainer,
	}
	tr.Spec.Runner.Env = trData.RunnerEnvVars
	tr.Spec.Parallelism = int32(trData.InstanceCount)
	tr.Spec.TestRunID = trData.TestRunID()

	// Building the argument list to k6.
	tr.Spec.Args = plzk6Args(w.plz.Name, trData.TestRunID(), trData)
}

// handle creates a new PLZ TestRun from the given test run id. The context is
// cancelled when the poller stops, so in-flight k8s calls abort on shutdown.
func (w *PLZWorker) handle(ctx context.Context, testRunId string) {
	tr := w.template.Create()

	// First check if such a test already exists
	namespacedName := types.NamespacedName{
		Name:      testrun.PLZTestName(testRunId),
		Namespace: tr.Namespace,
	}

	if err := w.k8sClient.Get(ctx, namespacedName, tr); err == nil || !errors.IsNotFound(err) {
		w.logger.Info(fmt.Sprintf("Test run `%s` has already been started.", testRunId))
		return
	}

	// Test does not exist so get its data and create it.

	trData, err := cloud.GetTestRunData(w.poller.Client, testRunId)
	if err != nil {
		w.logger.Error(err, fmt.Sprintf("Failed to retrieve test run data for `%s`", testRunId))
		return
	}
	if err = trData.Preprocess(); err != nil {
		w.logger.Error(err, fmt.Sprintf("Failed to preprocess test run data for `%s`", testRunId))
		// TODO: it'd be nice to fail fast with explicit error here, instead of this ~ waiting for Timeout.
		return
	}
	w.complete(tr, trData)

	w.logger.Info(fmt.Sprintf("PLZ test run has been prepared with image `%s` and `%d` instances",
		tr.Spec.Runner.Image, tr.Spec.Parallelism), "testRunId", testRunId)

	if err := ctrl.SetControllerReference(&w.plz, tr, scheme); err != nil {
		w.logger.Error(err, "Failed to set controller reference for the PLZ test run", "testRunId", testRunId)
	}

	if err := w.k8sClient.Create(ctx, tr); err != nil {
		w.logger.Error(err, "Failed to create PLZ test run", "testRunId", testRunId)
		return
	}

	// In v1.6.0, k6-operator switches PLZ TestRuns from using .spec.arguments to .spec.args.
	// On a cluster with an outdated TestRun CRD, .spec.args is silently
	// pruned as an unknown field (the object modified during Create):
	// the test would then run without cloud output and the user would see
	// only a timeout in GCk6 UI. So checking this case here, to fail explicitly instead.
	// TODO: remove it in a couple of releases.
	if len(tr.Spec.Args) == 0 {
		err := fmt.Errorf("TestRun was stored without .spec.args: the TestRun CRD on this cluster is outdated and must be upgraded (see v1.6.0 release notes)")
		w.logger.Error(err, "Aborting the PLZ test run", "testRunId", testRunId)

		if err := cloud.NotifyTestRun(ctx, w.poller.Client, trData.SecretsToken, testRunId, &cloud.TestRunNotification{
			Code:   cloud.K6OperatorStartError,
			Reason: "k6-operator: PLZ is misconfigured (outdated TestRun CRD); upgrade the k6-operator CRDs",
		}); err != nil {
			w.logger.Error(err, "Failed to notify k6 Cloud", "testRunId", testRunId)
		}

		if err := w.k8sClient.Delete(ctx, tr); err != nil {
			w.logger.Error(err, "Failed to delete the incomplete PLZ test run", "testRunId", testRunId)
		}
		return
	}

	w.logger.Info("Created new test run", "testRunId", testRunId)
}
