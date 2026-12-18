package main

import (
	"maps"
	"os"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func TestManagerCacheOptions(t *testing.T) {
	for _, key := range []string{"WATCH_NAMESPACE", "WATCH_NAMESPACES"} {
		// Restore the original value after the test, including whether it was set.
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct {
		name          string
		namespace     string
		namespaces    string
		wantNamespace []string
	}{
		{name: "all namespaces"},
		{name: "single namespace", namespace: "one", wantNamespace: []string{"one"}},
		{name: "multiple namespaces", namespaces: "one,two", wantNamespace: []string{"one", "two"}},
		{name: "WATCH_NAMESPACES takes precedence", namespace: "ignored", namespaces: "one,two", wantNamespace: []string{"one", "two"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.namespace != "" {
				t.Setenv("WATCH_NAMESPACE", tt.namespace)
			}
			if tt.namespaces != "" {
				t.Setenv("WATCH_NAMESPACES", tt.namespaces)
			}

			opts := managerCacheOptions()
			if got := slices.Sorted(maps.Keys(opts.DefaultNamespaces)); !slices.Equal(got, tt.wantNamespace) {
				t.Errorf("default cache namespaces = %v, want %v", got, tt.wantNamespace)
			}
			if len(opts.ByObject) != 1 || opts.DefaultLabelSelector != nil {
				t.Fatalf("expected a Pod-only cache selector, got ByObject = %v, DefaultLabelSelector = %v", opts.ByObject, opts.DefaultLabelSelector)
			}
			for obj, config := range opts.ByObject {
				if _, ok := obj.(*corev1.Pod); !ok || config.Label == nil || config.Namespaces != nil {
					t.Fatalf("expected a Pod selector that inherits the default namespaces, got %T: %+v", obj, config)
				}
				for _, pod := range []struct {
					labels labels.Set
					cached bool
				}{
					{labels: labels.Set{"app": "k6"}},
					{labels: labels.Set{}},
					{labels: labels.Set{"k6_cr": ""}, cached: true},
					{labels: labels.Set{"k6_cr": "sample", "runner": "true", "custom": "label"}, cached: true},
				} {
					if got := config.Label.Matches(pod.labels); got != pod.cached {
						t.Errorf("cache selector matches labels %v = %t, want %t", pod.labels, got, pod.cached)
					}
				}
			}
		})
	}
}
