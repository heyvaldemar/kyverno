package api

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	imageutils "github.com/kyverno/kyverno/pkg/utils/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Test_ImageExtractorParity checks that the built-in CEL image extractors and
// ExtractImagesFromResource read the same images, in the same categories, from the same
// resource, for every kind they support. See AGENTS.md in this package.
func Test_ImageExtractorParity(t *testing.T) {
	templatePath := []string{"spec", "template", "spec"}
	kinds := []struct {
		kind       string
		apiVersion string
		gvr        metav1.GroupVersionResource
		podSpec    []string
	}{
		{"Pod", "v1", metav1.GroupVersionResource{Version: "v1", Resource: "pods"}, []string{"spec"}},
		{"DaemonSet", "apps/v1", metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, templatePath},
		{"Deployment", "apps/v1", metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, templatePath},
		{"ReplicaSet", "apps/v1", metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}, templatePath},
		{"ReplicationController", "v1", metav1.GroupVersionResource{Version: "v1", Resource: "replicationcontrollers"}, templatePath},
		{"StatefulSet", "apps/v1", metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}, templatePath},
		{"Job", "batch/v1", metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, templatePath},
		{"CronJob", "batch/v1", metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, []string{"spec", "jobTemplate", "spec", "template", "spec"}},
	}

	specs := []struct {
		name    string
		podSpec string
		// want holds the image references of podSpec, as written there.
		want map[string][]string
	}{{
		name: "containers",
		podSpec: `{"containers": [
			{"name": "app", "image": "ghcr.io/example/app:v1"},
			{"name": "proxy", "image": "nginx:1.27"}
		]}`,
		want: map[string][]string{"containers": {"ghcr.io/example/app:v1", "nginx:1.27"}},
	}, {
		name: "init containers",
		podSpec: `{"initContainers": [
			{"name": "migrate", "image": "registry.example.com:5000/migrate:v2"},
			{"name": "wait", "image": "busybox"}
		]}`,
		want: map[string][]string{"initContainers": {"registry.example.com:5000/migrate:v2", "busybox"}},
	}, {
		name: "ephemeral containers",
		podSpec: `{"ephemeralContainers": [
			{"name": "debug", "image": "ghcr.io/example/debug@sha256:128c6e3534b842a2eec139999b8ce8aa9a2af9907e2b9269550809d18cd832a3"}
		]}`,
		want: map[string][]string{"ephemeralContainers": {"ghcr.io/example/debug@sha256:128c6e3534b842a2eec139999b8ce8aa9a2af9907e2b9269550809d18cd832a3"}},
	}, {
		name: "image volumes",
		podSpec: `{"volumes": [
			{"name": "model", "image": {"reference": "ghcr.io/example/model:v3", "pullPolicy": "Always"}},
			{"name": "data", "image": {"reference": "example/data"}}
		]}`,
		want: map[string][]string{"imageVolumes": {"ghcr.io/example/model:v3", "example/data"}},
	}, {
		name: "all categories",
		podSpec: `{
			"initContainers": [{"name": "migrate", "image": "ghcr.io/example/app:v1"}],
			"containers": [
				{"name": "app", "image": "ghcr.io/example/app:v1"},
				{"name": "worker", "image": "ghcr.io/example/app:v1"}
			],
			"ephemeralContainers": [{"name": "debug", "image": "busybox:1.37"}],
			"volumes": [
				{"name": "model", "image": {"reference": "ghcr.io/example/model:v3"}},
				{"name": "cache", "emptyDir": {}}
			]
		}`,
		want: map[string][]string{
			"initContainers":      {"ghcr.io/example/app:v1"},
			"containers":          {"ghcr.io/example/app:v1", "ghcr.io/example/app:v1"},
			"ephemeralContainers": {"busybox:1.37"},
			"imageVolumes":        {"ghcr.io/example/model:v3"},
		},
	}, {
		name: "entries without an image reference",
		podSpec: `{
			"containers": [
				{"name": "app", "image": "nginx:1.27"},
				{"name": "no-image"},
				{"name": "null-image", "image": null},
				{"name": "blank-image", "image": "  "}
			],
			"volumes": [
				{"name": "config", "configMap": {"name": "config"}},
				{"name": "null-image", "image": null},
				{"name": "no-reference", "image": {}},
				{"name": "blank-reference", "image": {"reference": "  "}}
			]
		}`,
		want: map[string][]string{"containers": {"nginx:1.27"}},
	}}

	var kindNames []string
	for _, k := range kinds {
		kindNames = append(kindNames, k.kind)
	}
	require.ElementsMatch(t, slices.Collect(maps.Keys(podSpecPaths)), kindNames, "every kind in podSpecPaths needs a parity case")

	base, err := compiler.NewBaseEnv()
	require.NoError(t, err)
	env, err := base.Extend(
		cel.Variable(compiler.ObjectKey, types.DynType),
		cel.Variable(compiler.OldObjectKey, types.DynType),
	)
	require.NoError(t, err)
	extractors, errs := compiler.CompileImageExtractorProfiles(field.NewPath("spec", "images"), env)
	require.Empty(t, errs)

	for _, k := range kinds {
		for _, s := range specs {
			t.Run(k.kind+"/"+s.name, func(t *testing.T) {
				var podSpec map[string]any
				require.NoError(t, json.Unmarshal([]byte(s.podSpec), &podSpec))
				resource := unstructured.Unstructured{Object: map[string]any{"apiVersion": k.apiVersion, "kind": k.kind}}
				require.NoError(t, unstructured.SetNestedMap(resource.Object, podSpec, k.podSpec...))

				celImages, err := compiler.ExtractImages(context.Background(), map[string]any{
					compiler.ObjectKey:    resource.Object,
					compiler.OldObjectKey: nil,
				}, extractors.ForResource(&k.gvr))
				require.NoError(t, err)
				apiImages, err := ExtractImagesFromResource(resource, cfg)
				require.NoError(t, err)

				fromAPI := map[string][]string{}
				for category, infos := range apiImages {
					for _, info := range infos {
						fromAPI[category] = append(fromAPI[category], info.String())
					}
					slices.Sort(fromAPI[category])
				}
				fromCEL := parsedImages(t, celImages)

				assert.Equal(t, fromCEL, fromAPI, "CEL extractors (expected) and ExtractImagesFromResource (actual) disagree")
				assert.Equal(t, parsedImages(t, s.want), fromCEL)
			})
		}
	}
}

// parsedImages parses each reference the way ExtractImagesFromResource does and sorts each
// category, keeping duplicates. Empty categories are left out.
func parsedImages(t *testing.T, images map[string][]string) map[string][]string {
	t.Helper()
	parsed := map[string][]string{}
	for category, references := range images {
		for _, reference := range references {
			info, err := imageutils.GetImageInfo(reference, cfg)
			require.NoError(t, err)
			parsed[category] = append(parsed[category], info.String())
		}
		slices.Sort(parsed[category])
	}
	return parsed
}
