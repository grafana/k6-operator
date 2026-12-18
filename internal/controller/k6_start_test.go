package controllers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/grafana/k6-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPodReadySince(t *testing.T) {
	t.Parallel()

	since := time.Now().Add(-time.Minute).Truncate(time.Second)
	tests := []struct {
		name       string
		conditions []corev1.PodCondition
		want       bool
		wantSince  time.Time
	}{
		{name: "no conditions"},
		{name: "not ready", conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}},
		{name: "only scheduled", conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}},
		{
			name:       "ready",
			conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since)}},
			want:       true,
			wantSince:  since,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: tt.conditions}}
			gotSince, got := podReadySince(pod)
			if got != tt.want {
				t.Errorf("podReadySince() ready = %v, want %v", got, tt.want)
			}
			if tt.want && !gotSince.Equal(tt.wantSince) {
				t.Errorf("podReadySince() since = %v, want %v", gotSince, tt.wantSince)
			}
		})
	}
}

// These tests run serially because stubRunnerHTTP replaces the default transport.
func TestStartJobsWaitsForReadyRunnerPods(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ready     corev1.ConditionStatus
		readyAgo  []time.Duration // per pod
		wantErr   bool
		wantProbe bool
	}{
		// Services don't route to unready pods: probing them can only fail.
		{name: "running but not ready", ready: corev1.ConditionFalse, readyAgo: []time.Duration{time.Minute, time.Minute}},
		// kube-proxy may not have picked up the endpoints yet: keep waiting.
		{name: "just ready, service unreachable", ready: corev1.ConditionTrue,
			readyAgo: []time.Duration{5 * time.Second, 5 * time.Second}, wantProbe: true},
		// The deadline counts from the pod that became ready last.
		{name: "one pod just ready, service unreachable", ready: corev1.ConditionTrue,
			readyAgo: []time.Duration{6 * time.Minute, 5 * time.Second}, wantProbe: true},
		{name: "ready past deadline, service unreachable", ready: corev1.ConditionTrue,
			readyAgo: []time.Duration{6 * time.Minute, 6 * time.Minute}, wantErr: true, wantProbe: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			probes := 0
			stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				probes++
				w.WriteHeader(http.StatusServiceUnavailable)
			})

			r, tr := runnerTestReconciler(t, 2)
			tr.Status.Stage = "created"
			v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
			v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
			addRunnerPods(t, r.Client, tr, tt.ready, tt.readyAgo)

			res, err := StartJobs(context.Background(), logr.Discard(), tr, r, nil)
			if tt.wantErr {
				if !errors.Is(err, errServiceNotReady) {
					t.Fatalf("err = %v, want %v", err, errServiceNotReady)
				}
			} else {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if res.RequeueAfter != time.Second {
					t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, time.Second)
				}
			}
			if (probes > 0) != tt.wantProbe {
				t.Errorf("service probes = %d, wantProbe %v", probes, tt.wantProbe)
			}
			if tr.Status.Stage != "created" {
				t.Errorf("stage = %q, want created", tr.Status.Stage)
			}
		})
	}
}

func addRunnerPods(t *testing.T, c client.Client, tr *v1alpha1.TestRun, ready corev1.ConditionStatus, readyAgo []time.Duration) {
	t.Helper()
	for i := 0; i < int(tr.Spec.Parallelism); i++ {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("runner-%d", i), Namespace: tr.Namespace,
				Labels: map[string]string{"app": "k6", "runner": "true", "k6_cr": tr.Name}},
		}
		if err := c.Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-readyAgo[i]))}},
		}
		if err := c.Status().Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
}

// Runs serially because stubRunnerHTTP replaces the default transport.
func TestStartJobsBuiltinStarterFailsTestRunWhenResumeFails(t *testing.T) {
	tests := []struct {
		name      string
		stopFails bool
	}{
		{name: "runners are stopped"},
		// the test run fails all the same
		{name: "runners can't be stopped", stopFails: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			var (
				mu      sync.Mutex
				resumes int
				stops   = map[string]bool{}
			)
			stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method != http.MethodPatch {
					writeRunnerStatus(w, true)
					return
				}

				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"stopped":true`) {
					stops[r.URL.Host] = true
					if tt.stopFails {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"errors":[{"title":"injected failure"}]}`))
						return
					}
					_, _ = w.Write([]byte(`{}`))
					return
				}

				resumes++
				// an error response from k6 itself, which is not retried
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"title":"Pause error"}]}`))
			})

			r, tr := runnerTestReconciler(t, 2)
			tr.Status.Stage = "created"
			v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
			v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
			addRunnerPods(t, r.Client, tr, corev1.ConditionTrue, []time.Duration{time.Minute, time.Minute})
			// UpdateStatus re-fetches the test run: store the stage it starts from
			stored := &v1alpha1.TestRun{}
			if err := r.Get(ctx, tr.NamespacedName(), stored); err != nil {
				t.Fatal(err)
			}
			stored.Status = *tr.Status.DeepCopy()
			if err := r.Status().Update(ctx, stored); err != nil {
				t.Fatal(err)
			}

			res, err := StartJobs(ctx, logr.Discard(), tr, r, nil)
			if err != nil {
				t.Fatalf("err = %v, want nil: a retry would wait for runner pods that may have finished", err)
			}
			if res != (ctrl.Result{}) {
				t.Errorf("result = %+v, want no requeue", res)
			}
			if resumes == 0 {
				t.Error("runners were not resumed")
			}
			// all runners, not only the one that failed: the others may have
			// been resumed, or may wait paused
			if len(stops) != int(tr.Spec.Parallelism) {
				t.Errorf("stopped runners = %d, want %d", len(stops), tr.Spec.Parallelism)
			}

			got := &v1alpha1.TestRun{}
			if err := r.Get(context.Background(), tr.NamespacedName(), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Stage != "error" {
				t.Errorf("stage = %q, want error", got.Status.Stage)
			}
			if !v1alpha1.IsTrue(got, v1alpha1.RunnersResumeFailed) {
				t.Error("RunnersResumeFailed is not stored as true")
			}
		})
	}
}

// Runs serially because stubRunnerHTTP replaces the default transport.
func TestStartJobsBuiltinStarterStopsRunnersWhenStatusUpdateFails(t *testing.T) {
	tests := []struct {
		name string
		// fails reports whether the status patch with this number (from 1)
		// fails. The first one stores RunnersResumeFailed, the next ones the
		// error stage.
		fails func(patch int) bool
		// committed makes a failed patch take effect, like a lost response.
		committed bool
		// cancelled cancels the reconcile with the first failed patch.
		cancelled bool
		// cancelAfterStops fails the stop requests and cancels the reconcile
		// once this many runners got one, as if the operator were shutting
		// down while stopping them; 0 never cancels it.
		cancelAfterStops int
		wantErr          bool
		wantStops        int
		wantStage        v1alpha1.Stage
	}{
		{
			name:      "condition update fails",
			fails:     func(patch int) bool { return patch == 1 },
			wantStops: 2, wantStage: "error",
		},
		{
			name:      "response of the condition update is lost",
			fails:     func(patch int) bool { return patch == 1 },
			committed: true,
			wantStops: 2, wantStage: "error",
		},
		{
			name:      "stage update is retried",
			fails:     func(patch int) bool { return patch == 2 },
			wantStops: 2, wantStage: "error",
		},
		{
			name:      "response of the stage update is lost",
			fails:     func(patch int) bool { return patch == 2 },
			committed: true,
			wantStops: 2, wantStage: "error",
		},
		{
			name:      "stage update keeps failing",
			fails:     func(patch int) bool { return patch >= 2 },
			wantErr:   true,
			wantStops: 2, wantStage: "created",
		},
		{
			name:      "reconcile is cancelled after the condition update",
			fails:     func(patch int) bool { return patch == 1 },
			committed: true, cancelled: true,
			wantErr:   true,
			wantStops: 0, wantStage: "created",
		},
		{
			name:             "reconcile is cancelled while the runners are stopped",
			fails:            func(int) bool { return false },
			cancelAfterStops: 2,
			wantErr:          true,
			wantStops:        2, wantStage: "created",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mu      sync.Mutex
				resumes int
				stops   = map[string]int{}
			)
			stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method != http.MethodPatch {
					writeRunnerStatus(w, true)
					return
				}

				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"stopped":true`) {
					stops[r.URL.Host]++
					if tt.cancelAfterStops > 0 && ctx.Err() == nil {
						if len(stops) == tt.cancelAfterStops {
							cancel()
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(`{}`))
					return
				}

				resumes++
				// an error response from k6 itself, which is not retried
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"title":"Pause error"}]}`))
			})

			r, tr := runnerTestReconciler(t, 2)
			tr.Status.Stage = "created"
			v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
			v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
			addRunnerPods(t, r.Client, tr, corev1.ConditionTrue, []time.Duration{time.Minute, time.Minute})
			// UpdateStatus re-fetches the test run: store the stage it starts from
			stored := &v1alpha1.TestRun{}
			if err := r.Get(ctx, tr.NamespacedName(), stored); err != nil {
				t.Fatal(err)
			}
			stored.Status = *tr.Status.DeepCopy()
			if err := r.Status().Update(ctx, stored); err != nil {
				t.Fatal(err)
			}

			healthy := r.Client
			patches := 0
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					if !tt.fails(patches) {
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					}
					if tt.committed {
						if err := c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
					}
					if tt.cancelled {
						cancel()
						return ctx.Err()
					}
					return errors.New("injected status failure")
				},
			})

			_, err := StartJobs(ctx, logr.Discard(), tr, r, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error: %t", err, tt.wantErr)
			}
			if len(stops) != tt.wantStops {
				t.Errorf("stopped runners = %d, want %d", len(stops), tt.wantStops)
			}

			got := &v1alpha1.TestRun{}
			if err := healthy.Get(context.Background(), tr.NamespacedName(), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Stage != tt.wantStage {
				t.Errorf("stage = %q, want %q", got.Status.Stage, tt.wantStage)
			}
			if !v1alpha1.IsTrue(got, v1alpha1.RunnersResumeFailed) {
				t.Error("RunnersResumeFailed is not stored as true")
			}
			if got.Status.Stage == "error" {
				return
			}

			// The next reconcile: stopped runner pods are no longer ready, and
			// the runners must be stopped again without resuming them.
			r.Client = healthy
			pods := &corev1.PodList{}
			if err := r.List(context.Background(), pods, tr.ListOptions()); err != nil {
				t.Fatal(err)
			}
			for i := range pods.Items {
				pods.Items[i].Status.Conditions[0].Status = corev1.ConditionFalse
				if err := r.Status().Update(context.Background(), &pods.Items[i]); err != nil {
					t.Fatal(err)
				}
			}
			clear(stops)
			resumesBefore := resumes

			if _, err := StartJobs(context.Background(), logr.Discard(), got, r, nil); err != nil {
				t.Fatalf("next reconcile: err = %v, want nil", err)
			}
			if resumes != resumesBefore {
				t.Errorf("next reconcile: %d resume requests, want none", resumes-resumesBefore)
			}
			if len(stops) != int(tr.Spec.Parallelism) {
				t.Errorf("next reconcile: stopped runners = %d, want %d", len(stops), tr.Spec.Parallelism)
			}
			if err := r.Get(context.Background(), tr.NamespacedName(), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Stage != "error" {
				t.Errorf("next reconcile: stage = %q, want error", got.Status.Stage)
			}
		})
	}
}

// Runs serially because stubRunnerHTTP replaces the default transport.
func TestStartJobsBuiltinStarterRetriesWhenResumeIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu      sync.Mutex
		resumed = map[string]bool{}
		patches int
		refused int
	)
	stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPatch {
			writeRunnerStatus(w, !resumed[r.URL.Host])
			return
		}

		patches++
		if resumed[r.URL.Host] {
			// like k6, refuse to resume a runner that is not paused
			refused++
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errors":[{"title":"Pause error"}]}`))
			return
		}
		resumed[r.URL.Host] = true
		if ctx.Err() == nil {
			// as if the operator were shutting down before the response arrived
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})

	r, tr := runnerTestReconciler(t, 2)
	tr.Status.Stage = "created"
	v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
	v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
	addRunnerPods(t, r.Client, tr, corev1.ConditionTrue, []time.Duration{time.Minute, time.Minute})

	if _, err := StartJobs(ctx, logr.Discard(), tr, r, nil); err == nil {
		t.Fatal("err = nil, want an error so that the reconcile is retried")
	}
	if patches == 0 {
		t.Error("runners were not resumed")
	}
	if tr.Status.Stage != "created" {
		t.Errorf("stage = %q, want created", tr.Status.Stage)
	}
	got := &v1alpha1.TestRun{}
	if err := r.Get(context.Background(), tr.NamespacedName(), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Stage == "error" {
		t.Error("stored stage = error, want it unchanged")
	}

	// The retried reconcile must skip the runners that were resumed above.
	if _, err := StartJobs(context.Background(), logr.Discard(), got, r, nil); err != nil {
		t.Fatalf("retry: err = %v, want nil", err)
	}
	if refused != 0 {
		t.Errorf("%d resume requests were sent to runners that were not paused", refused)
	}
	if len(resumed) != int(tr.Spec.Parallelism) {
		t.Errorf("resumed runners = %d, want %d", len(resumed), tr.Spec.Parallelism)
	}
	if got.Status.Stage != "started" {
		t.Errorf("retry: stage = %q, want started", got.Status.Stage)
	}
}

func TestStartJobsCreatesStarterJobWhenStarterIsSet(t *testing.T) {
	var patches atomic.Int32
	stubRunnerHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.Add(1)
		}
		writeRunnerStatus(w, true)
	})

	r, tr := runnerTestReconciler(t, 2)
	tr.Spec.Starter = &v1alpha1.Pod{}
	tr.Status.Stage = "created"
	v1alpha1.UpdateCondition(tr, v1alpha1.CloudPLZTestRun, metav1.ConditionFalse)
	v1alpha1.UpdateCondition(tr, v1alpha1.TestRunRunning, metav1.ConditionUnknown)
	addRunnerPods(t, r.Client, tr, corev1.ConditionTrue, []time.Duration{time.Minute, time.Minute})

	if _, err := StartJobs(context.Background(), logr.Discard(), tr, r, nil); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if n := patches.Load(); n != 0 {
		t.Errorf("%d resume requests were sent, want them to come from the starter job", n)
	}
	job := &batchv1.Job{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: tr.Namespace, Name: "test-starter"}, job); err != nil {
		t.Errorf("starter job: %v", err)
	}
	if tr.Status.Stage != "started" {
		t.Errorf("stage = %q, want started", tr.Status.Stage)
	}
}

// writeRunnerStatus responds like GET /v1/status of a k6 runner.
func writeRunnerStatus(w http.ResponseWriter, paused bool) {
	_, _ = fmt.Fprintf(w, `{"data":{"type":"status","id":"default","attributes":{"paused":%t}}}`, paused)
}
