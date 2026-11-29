package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeheadroomv1alpha1 "github.com/karlkfi/kube-headroom/api/v1alpha1"
)

func TestRateLimitsFrom(t *testing.T) {
	cases := []struct {
		name      string
		hc        *kubeheadroomv1alpha1.HeadroomConfig
		wantQPS   float32
		wantBurst int
	}{
		{
			name:      "nil config uses defaults",
			hc:        nil,
			wantQPS:   defaultClientQPS,
			wantBurst: defaultClientBurst,
		},
		{
			name:      "unset fields use defaults",
			hc:        &kubeheadroomv1alpha1.HeadroomConfig{},
			wantQPS:   defaultClientQPS,
			wantBurst: defaultClientBurst,
		},
		{
			name: "explicit values win",
			hc: &kubeheadroomv1alpha1.HeadroomConfig{Spec: kubeheadroomv1alpha1.HeadroomConfigSpec{
				RateLimits: kubeheadroomv1alpha1.RateLimits{ClientQPS: 200, ClientBurst: 400},
			}},
			wantQPS:   200,
			wantBurst: 400,
		},
		{
			name: "one field set, the other defaults",
			hc: &kubeheadroomv1alpha1.HeadroomConfig{Spec: kubeheadroomv1alpha1.HeadroomConfigSpec{
				RateLimits: kubeheadroomv1alpha1.RateLimits{ClientQPS: 75},
			}},
			wantQPS:   75,
			wantBurst: defaultClientBurst,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qps, burst := rateLimitsFrom(tc.hc)
			if qps != tc.wantQPS {
				t.Errorf("qps = %v, want %v", qps, tc.wantQPS)
			}
			if burst != tc.wantBurst {
				t.Errorf("burst = %v, want %v", burst, tc.wantBurst)
			}
		})
	}
}

// A resize patches an unstructured Pod and a status write a typed one, which
// controller-runtime sends through two REST clients. Both must spend one budget.
func TestShareClientRateLimitSpansRESTClients(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p","namespace":"n"}}`))
	}))
	defer srv.Close()

	cfg := &rest.Config{Host: srv.URL}
	shareClientRateLimit(cfg, 0.001, 2)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Pod"), meta.RESTScopeNamespace)
	c, err := client.New(cfg, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{}`))
	typed := &corev1.Pod{Name: "p", Namespace: "n"}
	untyped := &unstructured.Unstructured{}
	untyped.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
	untyped.SetName("p")
	untyped.SetNamespace("n")

	ctx := context.Background()
	if err := c.Patch(ctx, typed, patch); err != nil {
		t.Fatalf("typed patch: %v", err)
	}
	if err := c.Patch(ctx, untyped, patch); err != nil {
		t.Fatalf("unstructured patch: %v", err)
	}
	// The burst of 2 is spent across both clients, so a third request waits about
	// 1000s for a token. A bucket per client would still hold one for the typed client.
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err = c.Patch(short, typed, patch)
	if err == nil {
		t.Fatal("third request was admitted: the two clients do not share a budget")
	}
	if !strings.Contains(err.Error(), "rate limiter") {
		t.Fatalf("third request failed for another reason: %v", err)
	}
}
