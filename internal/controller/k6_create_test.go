package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	"github.com/grafana/k6-operator/pkg/cloud"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCreateJobSpecsExistingRunnerJob(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	newTestRun := func() *v1alpha1.TestRun {
		tr := &v1alpha1.TestRun{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "test-uid"},
			Spec: v1alpha1.TestRunSpec{
				Parallelism: 1,
				Script:      v1alpha1.K6Script{ConfigMap: v1alpha1.K6Configmap{Name: "test", File: "test.js"}},
			},
		}
		// A condition settled a minute ago: the guard reports a foreign job right away.
		v1alpha1.UpdateCondition(tr, v1alpha1.CloudTestRun, metav1.ConditionFalse)
		for i := range tr.Status.Conditions {
			tr.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
		}
		return tr
	}
	runnerJob := func() *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "test-1", Namespace: "default"}}
	}
	serviceKey := types.NamespacedName{Name: "test-service-1", Namespace: "default"}
	sti := cloud.NewSecretTokenInfo("", "default")

	t.Run("resumes when the job belongs to this test run", func(t *testing.T) {
		tr, job := newTestRun(), runnerJob()
		require.NoError(t, ctrl.SetControllerReference(tr, job, scheme))
		r := &TestRunReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build(), Scheme: scheme}

		_, recheck, err := createJobSpecs(context.Background(), logr.Discard(), tr, r, sti)

		require.NoError(t, err)
		require.False(t, recheck)
		require.NoError(t, r.Get(context.Background(), serviceKey, &corev1.Service{}))
	})

	t.Run("rejects a job that belongs to something else", func(t *testing.T) {
		tr := newTestRun()
		r := &TestRunReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(runnerJob()).Build(), Scheme: scheme}

		_, _, err := createJobSpecs(context.Background(), logr.Discard(), tr, r, sti)

		require.Error(t, err)
		require.True(t, apierrors.IsNotFound(r.Get(context.Background(), serviceKey, &corev1.Service{})))
	})

	t.Run("does not adopt a later runner job that belongs to something else", func(t *testing.T) {
		tr := newTestRun()
		tr.Spec.Parallelism = 2
		leftover := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "test-2", Namespace: "default"}}
		r := &TestRunReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(leftover).Build(), Scheme: scheme}

		_, _, err := createJobSpecs(context.Background(), logr.Discard(), tr, r, sti)

		require.Error(t, err)
		secondService := types.NamespacedName{Name: "test-service-2", Namespace: "default"}
		require.True(t, apierrors.IsNotFound(r.Get(context.Background(), secondService, &corev1.Service{})))
	})

	t.Run("waits and then resumes when a stale read misses its own job", func(t *testing.T) {
		tr, job := newTestRun(), runnerJob()
		require.NoError(t, ctrl.SetControllerReference(tr, job, scheme))
		// The first two reads of the job miss, as a lagging cache would:
		// once in the guard and once in the helper before Create.
		misses := 2
		k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isJob := obj.(*batchv1.Job); isJob && misses > 0 {
					misses--
					return apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &TestRunReconciler{Client: k8sClient, Scheme: scheme}

		// First pass: the job turns out to exist, ownership unknown. No error, look again.
		res, recheck, err := createJobSpecs(context.Background(), logr.Discard(), tr, r, sti)
		require.NoError(t, err)
		require.True(t, recheck)
		require.Equal(t, time.Second, res.RequeueAfter)

		// Second pass: the read works, the job is ours, creation resumes.
		_, recheck, err = createJobSpecs(context.Background(), logr.Discard(), tr, r, sti)
		require.NoError(t, err)
		require.False(t, recheck)
		require.NoError(t, r.Get(context.Background(), serviceKey, &corev1.Service{}))
	})
}
