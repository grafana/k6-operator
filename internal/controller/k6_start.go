package controllers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	"github.com/grafana/k6-operator/pkg/cloud"
	"github.com/grafana/k6-operator/pkg/resources/jobs"
	"github.com/grafana/k6-operator/pkg/testrun"
	"go.k6.io/k6/v2/cloudapi"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
)

// StartJobs in the Ready phase using a curl container
func StartJobs(ctx context.Context, log logr.Logger, k6 *v1alpha1.TestRun, r *TestRunReconciler, cloudClient *cloudapi.Client) (res ctrl.Result, err error) {
	// It may take some time to get Services up, so check in frequently
	res = ctrl.Result{RequeueAfter: time.Second}

	if len(k6.GetStatus().TestRunID) > 0 {
		log = log.WithValues("testRunId", k6.GetStatus().TestRunID)
	}

	opts := k6.ListOptions()

	// Resuming failed, and the runners may not be stopped yet. Stopped runner
	// pods are no longer ready, so don't wait for them.
	if v1alpha1.IsTrue(k6, v1alpha1.RunnersResumeFailed) {
		sl := &v1.ServiceList{}
		if err = r.List(ctx, sl, opts); err != nil {
			return ctrl.Result{}, err
		}

		var hostnames []string
		for _, service := range sl.Items {
			hostnames = append(hostnames, service.Spec.ClusterIP)
		}
		return stopRunnersAndFail(ctx, log, k6, r, hostnames)
	}

	log.Info("Waiting for pods to get ready")

	pl := &v1.PodList{}
	if err = r.List(ctx, pl, opts); err != nil {
		log.Error(err, "Could not list pods")
		return res, nil
	}

	var (
		count     int
		lastReady time.Time
	)
	for _, pod := range pl.Items {
		if v1alpha1.IsTrue(k6, v1alpha1.CloudPLZTestRun) {
			if failure := runnerExitError(pod, true); failure != nil {
				notifyPLZ(ctx, log, k6, cloudClient, failure)
				return res, nil
			}
		}
		readySince, ready := podReadySince(&pod)
		if !ready {
			continue
		}
		if readySince.After(lastReady) {
			lastReady = readySince
		}
		count++
	}

	log.Info(fmt.Sprintf("%d/%d runner pods ready", count, k6.GetSpec().Parallelism))

	if count != int(k6.GetSpec().Parallelism) {
		if t, ok := v1alpha1.LastUpdate(k6, v1alpha1.TestRunRunning); !ok {
			// this should never happen
			return res, errors.New("cannot find condition TestRunRunning")
		} else {
			// let's try this approach
			if time.Since(t) > startupDeadline {
				msg := fmt.Sprintf(errMessageTooLong, "runner pods", "runner jobs and pods")
				log.Info(msg)

				if v1alpha1.IsTrue(k6, v1alpha1.CloudTestRun) {
					sendCloudError(ctx, log, k6, cloudClient, cloud.K6OperatorStartError, msg)
				}
			}
		}

		return res, nil
	}

	// services

	log.Info("Waiting for services to get ready")

	hostnames, err := r.hostnames(ctx, log, true, opts)
	log.Info(fmt.Sprintf("err: %v, hostnames: %v", err, hostnames))
	if errors.Is(err, errServiceNotReady) && time.Since(lastReady) < startupDeadline {
		log.Info("Waiting for runner services to become reachable", "reason", err.Error())
		return res, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	log.Info(fmt.Sprintf("%d/%d services ready", len(hostnames), k6.GetSpec().Parallelism))

	// setup

	if v1alpha1.IsTrue(k6, v1alpha1.CloudPLZTestRun) {
		if _, exists := v1alpha1.LastUpdate(k6, v1alpha1.SetupExecuted); exists &&
			v1alpha1.IsUnknown(k6, v1alpha1.SetupExecuted) {
			return res, nil
		}

		if !v1alpha1.IsTrue(k6, v1alpha1.SetupExecuted) {
			v1alpha1.UpdateCondition(k6, v1alpha1.SetupExecuted, metav1.ConditionUnknown)
			if err = r.Status().Update(ctx, k6); err != nil {
				return ctrl.Result{}, err
			}

			if err, retry := runSetup(ctx, hostnames, log); err != nil {
				if retry {
					v1alpha1.UpdateCondition(k6, v1alpha1.SetupExecuted, metav1.ConditionFalse)
					if _, statusErr := r.UpdateStatus(ctx, k6, log); statusErr != nil {
						return ctrl.Result{}, errors.Join(err, statusErr)
					}
					return ctrl.Result{}, err
				}

				log.Error(err, "Setup function failed, requesting abort.")
				sendCloudError(ctx, log, k6, cloudClient, cloud.SetupError, fmt.Sprintf("setup function failed: %v", err))

				return ctrl.Result{Requeue: false}, nil
			}

			v1alpha1.UpdateCondition(k6, v1alpha1.SetupExecuted, metav1.ConditionTrue)
			if _, err = r.UpdateStatus(ctx, k6, log); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// starter

	if k6.UsesBuiltinStarter() {
		// ResumeRunners already retries each runner. If it still fails, some
		// runners may have started: a retry from here would wait for all
		// runner pods to be running again, which never happens once the
		// resumed ones finish. Stop the runners and fail the test run instead.
		if err = testrun.ResumeRunners(ctx, hostnames); err != nil {
			// A cancelled reconcile (e.g. operator shutdown) says nothing
			// about the runners: retry instead of aborting the test.
			if ctx.Err() != nil {
				return ctrl.Result{}, err
			}

			log.Error(err, "Failed to resume runners")
			sendCloudError(ctx, log, k6, cloudClient, cloud.K6OperatorStartError, fmt.Sprintf("Failed to resume runners: %v", err))

			// Stopped runner pods are no longer ready: the condition brings
			// a later reconcile back to stopping them, see above.
			v1alpha1.UpdateCondition(k6, v1alpha1.RunnersResumeFailed, metav1.ConditionTrue)
			if _, err = r.UpdateStatus(ctx, k6, log); err != nil {
				// resumed runners may finish before a retry: stop them now
				log.Error(err, "Failed to store the resume failure")
			}
			return stopRunnersAndFail(ctx, log, k6, r, hostnames)
		}

		log.Info("Resumed all runners")
	} else {
		starter := jobs.NewStarterJob(k6, hostnames)

		if err = ctrl.SetControllerReference(k6, starter, r.Scheme); err != nil {
			log.Error(err, "Failed to set controller reference for the start job")
		}

		created, err := createJobIfNotExists(ctx, r.Client, starter)
		if err != nil {
			log.Error(err, "Failed to launch k6 test starter")
			return res, nil
		}

		if created {
			log.Info("Created starter job")
		} else {
			log.Info("Starter job already exists")
		}
	}

	log.Info("Changing stage of TestRun status to started")
	k6.GetStatus().Stage = "started"
	v1alpha1.UpdateCondition(k6, v1alpha1.TestRunRunning, metav1.ConditionTrue)

	if updateHappened, err := r.UpdateStatus(ctx, k6, log); err != nil {
		return ctrl.Result{}, err
	} else if updateHappened {
		return ctrl.Result{Requeue: true}, nil
	}
	return ctrl.Result{}, nil
}

// stopRunnersAndFail stops all runners, resumed or paused, and moves the test
// run to the error stage: nothing stops them once it is in that stage.
func stopRunnersAndFail(ctx context.Context, log logr.Logger, k6 *v1alpha1.TestRun, r *TestRunReconciler, hostnames []string) (ctrl.Result, error) {
	if err := testrun.StopRunners(ctx, hostnames); err != nil {
		// RunnersResumeFailed brings the next reconcile back here
		if ctx.Err() != nil {
			return ctrl.Result{}, err
		}
		log.Error(err, "Failed to stop runners")
	}

	// Retry in place in case RunnersResumeFailed couldn't be stored either.
	log.Info("Changing stage of TestRun status to error")
	k6.GetStatus().Stage = "error"
	err := retry.OnError(retry.DefaultBackoff, func(error) bool { return ctx.Err() == nil }, func() error {
		_, err := r.UpdateStatus(ctx, k6, log)
		return err
	})
	return ctrl.Result{}, err
}
