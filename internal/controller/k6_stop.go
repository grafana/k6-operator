package controllers

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	"github.com/grafana/k6-operator/pkg/resources/jobs"
	"github.com/grafana/k6-operator/pkg/testrun"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StopJobs stops the runners, from the operator or with a stop job if the
// starter is set. It assumes that Services of the runners are already up and
// test is being executed.
func StopJobs(ctx context.Context, log logr.Logger, k6 *v1alpha1.TestRun, r *TestRunReconciler) (res ctrl.Result, err error) {
	if len(k6.GetStatus().TestRunID) > 0 {
		log = log.WithValues("testRunId", k6.GetStatus().TestRunID)
	}

	selector := labels.SelectorFromSet(map[string]string{
		"app":    "k6",
		"k6_cr":  k6.NamespacedName().Name,
		"runner": "true",
	})

	opts := &client.ListOptions{LabelSelector: selector, Namespace: k6.NamespacedName().Namespace}

	var hostnames []string
	sl := &v1.ServiceList{}

	if err = r.List(ctx, sl, opts); err != nil {
		log.Error(err, "Could not list services")
		return res, nil
	}

	for _, service := range sl.Items {
		hostnames = append(hostnames, service.Spec.ClusterIP)
	}

	if k6.UsesBuiltinStarter() {
		if err = testrun.StopRunners(ctx, hostnames); err != nil {
			// The status isn't stored yet, so the next reconcile gets back here.
			if ctx.Err() != nil {
				return ctrl.Result{}, err
			}
			// Runners that have finished can't be reached: don't retry.
			log.Error(err, "Failed to stop runners")
		} else {
			log.Info("Stopped all runners")
		}
	} else {
		stopJob := jobs.NewStopJob(k6, hostnames)

		if err = ctrl.SetControllerReference(k6, stopJob, r.Scheme); err != nil {
			log.Error(err, "Failed to set controller reference for the stop job")
		}

		created, err := createJobIfNotExists(ctx, r.Client, stopJob)
		if err != nil {
			log.Error(err, "Failed to launch k6 test stop job.")
			return res, nil
		}

		if created {
			log.Info("Created stop job")
		} else {
			log.Info("Stop job already exists")
		}
	}

	log.Info("Changing stage of TestRun status to stopped")
	k6.GetStatus().Stage = "stopped"
	v1alpha1.UpdateCondition(k6, v1alpha1.TestRunRunning, metav1.ConditionFalse)
	v1alpha1.UpdateCondition(k6, v1alpha1.CloudTestRunAborted, metav1.ConditionTrue)

	if updateHappened, err := r.UpdateStatus(ctx, k6, log); err != nil {
		return ctrl.Result{}, err
	} else if updateHappened {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, nil
}
