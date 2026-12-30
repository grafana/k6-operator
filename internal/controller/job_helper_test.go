package controllers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestStarterAndStopperJobOwnership(t *testing.T) {
	// Run serially because stubRunnerHTTP replaces the default transport.
	stubRunnerHTTP(t, func(w http.ResponseWriter, _ *http.Request) {
		writeRunnerStatus(w, true)
	})

	for _, job := range []struct {
		role          string
		before, after v1alpha1.Stage
	}{
		{"starter", "created", "started"},
		{"stopper", "started", "stopped"},
	} {
		for _, tc := range []struct {
			name     string
			exists   bool
			ownerUID types.UID
			advance  bool
		}{
			{"missing", false, "", true},
			{"retry", true, "current", true},
			{"previous TestRun", true, "previous", false},
			{"no owner", true, "", false},
		} {
			t.Run(job.role+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				r, tr := runnerTestReconciler(t, 1)
				tr.UID = "current"
				tr.Spec.Starter = &v1alpha1.Pod{}
				require.NoError(t, r.Update(ctx, tr))
				tr.Status.Stage = job.before
				if job.role == "starter" {
					v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
					v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
					addRunnerPods(t, r.Client, tr, corev1.ConditionTrue, []time.Duration{time.Minute})
				}
				require.NoError(t, r.Status().Update(ctx, tr))
				key := client.ObjectKey{Namespace: tr.Namespace, Name: tr.Name + "-" + job.role}
				existing := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
				if tc.exists {
					if tc.ownerUID != "" {
						owner := tr.DeepCopy()
						owner.UID = tc.ownerUID
						require.NoError(t, ctrl.SetControllerReference(owner, existing, r.Scheme))
					}
					require.NoError(t, r.Create(ctx, existing))
				}

				var err error
				if job.role == "starter" {
					_, err = StartJobs(ctx, logr.Discard(), tr, r, nil)
				} else {
					_, err = StopJobs(ctx, logr.Discard(), tr, r)
				}
				want := job.before
				if tc.advance {
					require.NoError(t, err)
					want = job.after
				} else if job.role == "stopper" {
					// A foreign Job may be deleted without triggering a reconcile for this TestRun.
					require.Error(t, err)
				}
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(tr), tr))
				require.Equal(t, want, tr.Status.Stage)
				stored := &batchv1.Job{}
				require.NoError(t, r.Get(ctx, key, stored))
				if tc.exists {
					require.Equal(t, existing.OwnerReferences, stored.OwnerReferences)
					require.Equal(t, existing.ResourceVersion, stored.ResourceVersion)
				} else {
					require.True(t, metav1.IsControlledBy(stored, tr))
				}
			})
		}
	}
}

func TestCreateIfNotExistsService(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service-1",
			Namespace: "default",
		},
	}

	t.Run("creates a missing service", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

		created, err := createIfNotExists(context.Background(), k8sClient, service.DeepCopy(), nil)

		require.NoError(t, err)
		require.True(t, created)
		require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(service), &corev1.Service{}))
	})

	t.Run("keeps an existing service", func(t *testing.T) {
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service.DeepCopy()).Build()

		created, err := createIfNotExists(context.Background(), k8sClient, service.DeepCopy(), nil)

		require.NoError(t, err)
		require.False(t, created)
	})
}
