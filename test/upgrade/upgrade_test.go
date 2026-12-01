package upgrade

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	kubeheadroomv1beta1 "github.com/karlkfi/kube-headroom/api/v1beta1"
)

const (
	group   = kubeheadroomv1beta1.GroupName
	crdName = "headroomconfigs." + group
)

var (
	// releasedCRDDir holds the CRD exactly as v0.2.0 shipped it: v1alpha1 only,
	// served and storage. It is a frozen fixture, never regenerated.
	releasedCRDDir = filepath.Join("testdata", "v0.2.0")
	// currentCRDPath is the generated CRD that 'make helm-sync' copies into the
	// kube-headroom-crds chart, so upgrading to it is upgrading to the chart.
	currentCRDPath = filepath.Join("..", "..", "config", "crd", "bases", "kube-headroom.dev_headroomconfigs.yaml")

	v1alpha1GVK = schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: "HeadroomConfig"}
	v1beta1GVK  = schema.GroupVersionKind{Group: group, Version: "v1beta1", Kind: "HeadroomConfig"}

	singleton = types.NamespacedName{Name: kubeheadroomv1beta1.SingletonName}
)

func loadCRD(path string) *apiextensionsv1.CustomResourceDefinition {
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	crd := &apiextensionsv1.CustomResourceDefinition{}
	Expect(utilyaml.UnmarshalStrict(raw, crd)).To(Succeed())
	return crd
}

func versionsByName(
	crd *apiextensionsv1.CustomResourceDefinition,
) map[string]apiextensionsv1.CustomResourceDefinitionVersion {
	out := map[string]apiextensionsv1.CustomResourceDefinitionVersion{}
	for _, v := range crd.Spec.Versions {
		out[v.Name] = v
	}
	return out
}

func newUnstructured(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// warningRecorder keeps every warning header the apiserver sends.
type warningRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *warningRecorder) HandleWarningHeaderWithContext(_ context.Context, _ int, _ string, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, text)
}

func (r *warningRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.msgs
	r.msgs = nil
	return out
}

// The schemas must stay identical because the CRD converts with strategy None,
// which rewrites apiVersion and nothing else.
var _ = Describe("The served HeadroomConfig versions", func() {
	It("share one schema, so strategy None loses nothing", func() {
		crd := loadCRD(currentCRDPath)
		Expect(crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy == apiextensionsv1.NoneConverter).To(BeTrue())

		versions := versionsByName(crd)
		Expect(versions).To(HaveLen(2))
		alpha, beta := versions["v1alpha1"], versions["v1beta1"]

		Expect(equality.Semantic.DeepEqual(alpha.Schema, beta.Schema)).To(BeTrue(), "v1alpha1 and v1beta1 schemas differ")
		Expect(equality.Semantic.DeepEqual(alpha.Subresources, beta.Subresources)).To(BeTrue())
		Expect(equality.Semantic.DeepEqual(alpha.AdditionalPrinterColumns, beta.AdditionalPrinterColumns)).To(BeTrue())

		Expect(beta.Storage).To(BeTrue())
		Expect(beta.Deprecated).To(BeFalse())
		Expect(alpha.Storage).To(BeFalse())
		Expect(alpha.Served).To(BeTrue())
		Expect(alpha.Deprecated).To(BeTrue())
	})
})

var _ = Describe("Upgrading the CRD from v0.2.0", Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		testEnv  *envtest.Environment
		cfg      *rest.Config
		c        client.Client
		warnings *warningRecorder
		warnC    client.Client
		before   *unstructured.Unstructured
	)

	newClient := func(cfg *rest.Config) client.Client {
		s := runtime.NewScheme()
		Expect(kubeheadroomv1beta1.AddToScheme(s)).To(Succeed())
		Expect(apiextensionsv1.AddToScheme(s)).To(Succeed())
		cl, err := client.New(cfg, client.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())
		return cl
	}

	BeforeAll(func() {
		ctx, cancel = context.WithCancel(context.Background())
		testEnv = &envtest.Environment{
			CRDDirectoryPaths:     []string{releasedCRDDir},
			ErrorIfCRDPathMissing: true,
		}
		if dir := getFirstFoundEnvTestBinaryDir(); dir != "" {
			testEnv.BinaryAssetsDirectory = dir
		}
		var err error
		cfg, err = testEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		c = newClient(cfg)
	})

	AfterAll(func() {
		cancel()
		Eventually(testEnv.Stop, time.Minute, time.Second).Should(Succeed())
	})

	It("starts from a CRD that serves only v1alpha1", func() {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(c.Get(ctx, types.NamespacedName{Name: crdName}, crd)).To(Succeed())
		Expect(versionsByName(crd)).To(HaveLen(1))
		Expect(versionsByName(crd)).To(HaveKey("v1alpha1"))
	})

	It("stores a v1alpha1 cluster object with non-default spec and status", func() {
		hc := newUnstructured(v1alpha1GVK)
		hc.SetName(kubeheadroomv1beta1.SingletonName)
		hc.Object["spec"] = map[string]any{
			"dryRun":             false,
			"maxMultiplier":      "4",
			"quantum":            "20m",
			"debouncePeriod":     "5s",
			"deadband":           map[string]any{"growPercent": int64(20), "shrinkPercent": int64(8)},
			"excludedNamespaces": []any{"kube-system", "batch"},
			"excludedOwners":     []any{map[string]any{"kind": "DaemonSet", "apiGroup": "apps"}},
			"namespaceSelector": map[string]any{
				"matchLabels": map[string]any{kubeheadroomv1beta1.LabelMode: kubeheadroomv1beta1.ModeManaged},
			},
			"webhook": map[string]any{"enabled": false, "initialMultiplier": "3"},
		}
		Expect(c.Create(ctx, hc)).To(Succeed())

		hc.Object["status"] = map[string]any{
			"observedGeneration": int64(1), "managedPods": int64(3), "managedNodes": int64(1),
		}
		Expect(c.Status().Update(ctx, hc)).To(Succeed())

		before = newUnstructured(v1alpha1GVK)
		Expect(c.Get(ctx, singleton, before)).To(Succeed())
		Expect(before.Object["status"]).To(HaveKeyWithValue("managedPods", int64(3)))
	})

	It("upgrades the CRD in place to the current one", func() {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(c.Get(ctx, types.NamespacedName{Name: crdName}, crd)).To(Succeed())
		crd.Spec = loadCRD(currentCRDPath).Spec
		Expect(c.Update(ctx, crd)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &apiextensionsv1.CustomResourceDefinition{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: crdName}, got)).To(Succeed())
			g.Expect(got.Status.AcceptedNames.Kind).To(Equal("HeadroomConfig"))
			g.Expect(versionsByName(got)).To(HaveKey("v1beta1"))
			// A fresh client re-reads discovery, which caches the served versions.
			g.Expect(newClient(cfg).Get(ctx, singleton, &kubeheadroomv1beta1.HeadroomConfig{})).To(Succeed())
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		c = newClient(cfg)
		warnings = &warningRecorder{}
		warnCfg := rest.CopyConfig(cfg)
		warnCfg.WarningHandlerWithContext = warnings
		warnC = newClient(warnCfg)
	})

	It("leaves the stored object untouched", func() {
		after := newUnstructured(v1alpha1GVK)
		Expect(c.Get(ctx, singleton, after)).To(Succeed())
		Expect(after.GetUID()).To(Equal(before.GetUID()))
		Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()))
		Expect(after.Object["spec"]).To(Equal(before.Object["spec"]))
		Expect(after.Object["status"]).To(Equal(before.Object["status"]))
	})

	It("reads the same object back through v1beta1", func() {
		asBeta := newUnstructured(v1beta1GVK)
		Expect(c.Get(ctx, singleton, asBeta)).To(Succeed())
		Expect(asBeta.GetAPIVersion()).To(Equal(v1beta1GVK.GroupVersion().String()))
		Expect(asBeta.GetResourceVersion()).To(Equal(before.GetResourceVersion()))
		Expect(asBeta.Object["spec"]).To(Equal(before.Object["spec"]))
		Expect(asBeta.Object["status"]).To(Equal(before.Object["status"]))

		typed := &kubeheadroomv1beta1.HeadroomConfig{}
		Expect(c.Get(ctx, singleton, typed)).To(Succeed())
		Expect(typed.Spec.DryRun).To(HaveValue(BeFalse()))
		Expect(typed.Spec.MaxMultiplier.String()).To(Equal("4"))
		Expect(typed.Spec.ExcludedOwners).To(ConsistOf(
			kubeheadroomv1beta1.ExcludedOwner{Kind: "DaemonSet", APIGroup: "apps"},
		))
		Expect(typed.Spec.Webhook.Enabled).To(HaveValue(BeFalse()))
		Expect(typed.Status.ManagedPods).To(Equal(int32(3)))
	})

	It("records v1alpha1 in storedVersions until a migration rewrites it", func() {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(c.Get(ctx, types.NamespacedName{Name: crdName}, crd)).To(Succeed())
		Expect(crd.Status.StoredVersions).To(ConsistOf("v1alpha1", "v1beta1"))
	})

	It("warns on v1alpha1 requests and not on v1beta1 ones", func() {
		warnings.take()
		Expect(warnC.Get(ctx, singleton, newUnstructured(v1alpha1GVK))).To(Succeed())
		deprecated := ContainSubstring("kube-headroom.dev/v1alpha1 HeadroomConfig is deprecated")
		Expect(warnings.take()).To(ContainElement(deprecated))

		Expect(warnC.Get(ctx, singleton, newUnstructured(v1beta1GVK))).To(Succeed())
		Expect(warnings.take()).To(BeEmpty())
	})

	It("reads a v1beta1 write back through v1alpha1", func() {
		typed := &kubeheadroomv1beta1.HeadroomConfig{}
		Expect(c.Get(ctx, singleton, typed)).To(Succeed())
		typed.Spec.Quantum = resource.MustParse("50m")
		Expect(c.Update(ctx, typed)).To(Succeed())

		asAlpha := newUnstructured(v1alpha1GVK)
		Expect(c.Get(ctx, singleton, asAlpha)).To(Succeed())
		Expect(asAlpha.Object["spec"]).To(HaveKeyWithValue("quantum", "50m"))
		Expect(asAlpha.Object["spec"]).To(HaveKeyWithValue("maxMultiplier", "4"))
	})

	It("refuses to roll the CRD back to v0.2.0 once v1beta1 is stored", func() {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(c.Get(ctx, types.NamespacedName{Name: crdName}, crd)).To(Succeed())
		crd.Spec = loadCRD(filepath.Join(releasedCRDDir, "kube-headroom.dev_headroomconfigs.yaml")).Spec
		err := c.Update(ctx, crd)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "want Invalid, got %v", err)
		Expect(err.Error()).To(ContainSubstring("storedVersions"))
	})

	DescribeTable("keeps the singleton rule on every served version",
		func(gvk schema.GroupVersionKind) {
			hc := newUnstructured(gvk)
			hc.SetName("not-cluster")
			hc.Object["spec"] = map[string]any{}
			err := c.Create(ctx, hc)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "want Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring("the only allowed name is 'cluster'"))
		},
		Entry("v1alpha1", v1alpha1GVK),
		Entry("v1beta1", v1beta1GVK),
	)
})
