package controllers

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Runs serially because stubRunnerHTTP replaces the default transport.
func TestStopJobs(t *testing.T) {
	tests := []struct {
		name    string
		starter *v1alpha1.Pod
		// respond answers a stop request.
		respond func(w http.ResponseWriter)
		// cancelAfter cancels the reconcile once this many runners got a
		// stop request; 0 never cancels it.
		cancelAfter int
		wantErr     bool
		wantStops   int
		wantJob     bool
		wantStage   v1alpha1.Stage
	}{
		{
			name:      "runners are stopped",
			respond:   func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{}`)) },
			wantStops: 2, wantStage: "stopped",
		},
		{
			// e.g. runners that have finished: they won't answer a retry either
			name: "runners can't be stopped",
			respond: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"title":"injected failure"}]}`))
			},
			wantStops: 2, wantStage: "stopped",
		},
		{
			name: "reconcile is cancelled",
			// as if the operator were shutting down while waiting to retry
			respond:     func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) },
			cancelAfter: 2,
			wantErr:     true,
			wantStops:   2, wantStage: "started",
		},
		{
			name:      "starter is set",
			starter:   &v1alpha1.Pod{},
			respond:   func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{}`)) },
			wantJob:   true,
			wantStage: "stopped",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mu    sync.Mutex
				stops = map[string]bool{}
			)
			stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPatch || !strings.Contains(string(body), `"stopped":true`) {
					t.Errorf("unexpected request: %s %s %s", r.Method, r.URL, body)
					return
				}
				stops[r.URL.Host] = true
				if len(stops) == tt.cancelAfter {
					cancel()
				}
				tt.respond(w)
			})

			r, tr := runnerTestReconciler(t, 2)
			tr.Spec.Starter = tt.starter
			v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
			v1alpha1.UpdateCondition(tr, v1alpha1.CloudTestRun, metav1.ConditionTrue)
			// UpdateStatus re-fetches the test run: store the stage it starts from
			stored := &v1alpha1.TestRun{}
			if err := r.Get(ctx, tr.NamespacedName(), stored); err != nil {
				t.Fatal(err)
			}
			stored.Spec.Starter = tt.starter
			if err := r.Update(ctx, stored); err != nil {
				t.Fatal(err)
			}
			stored.Status = *tr.Status.DeepCopy()
			if err := r.Status().Update(ctx, stored); err != nil {
				t.Fatal(err)
			}

			_, err := StopJobs(ctx, logr.Discard(), tr, r)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error: %t", err, tt.wantErr)
			}
			if len(stops) != tt.wantStops {
				t.Errorf("stopped runners = %d, want %d", len(stops), tt.wantStops)
			}

			job := &batchv1.Job{}
			err = r.Get(context.Background(), client.ObjectKey{Namespace: tr.Namespace, Name: "test-stopper"}, job)
			if tt.wantJob && err != nil {
				t.Errorf("stop job: %v", err)
			}
			if !tt.wantJob && !apierrors.IsNotFound(err) {
				t.Errorf("stop job: err = %v, want it not to be created", err)
			}

			got := &v1alpha1.TestRun{}
			if err := r.Get(context.Background(), tr.NamespacedName(), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Stage != tt.wantStage {
				t.Errorf("stage = %q, want %q", got.Status.Stage, tt.wantStage)
			}
			// The next reconcile gets back to StopJobs only while CloudTestRunAborted is false.
			if tt.wantStage == "stopped" {
				if !v1alpha1.IsTrue(got, v1alpha1.CloudTestRunAborted) || !v1alpha1.IsFalse(got, v1alpha1.TestRunRunning) {
					t.Errorf("conditions = %+v, want CloudTestRunAborted true and TestRunRunning false", got.Status.Conditions)
				}
			} else if !v1alpha1.IsFalse(got, v1alpha1.CloudTestRunAborted) || !v1alpha1.IsTrue(got, v1alpha1.TestRunRunning) {
				t.Errorf("conditions = %+v, want them unchanged", got.Status.Conditions)
			}
		})
	}
}
