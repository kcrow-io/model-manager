package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	openapivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	kjson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"
)

func loadSchema(t *testing.T, plural string) *ext.JSONSchemaProps {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "models.modelmanager.io_"+plural+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var v1 extv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &v1); err != nil {
		t.Fatal(err)
	}
	var crd ext.CustomResourceDefinition
	if err := extv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1, &crd, nil); err != nil {
		t.Fatal(err)
	}
	crd.Status.StoredVersions = []string{"v1alpha1"}
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &crd); len(errs) > 0 {
		t.Fatalf("CRD %s invalid: %v", plural, errs)
	}
	if crd.Spec.Validation != nil {
		return crd.Spec.Validation.OpenAPIV3Schema
	}
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

func TestExamples(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "examples", "*", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	plurals := map[string]string{"ModelArtifact": "modelartifacts", "ModelDeploy": "modeldeploys", "ModelTest": "modeltests"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			jsonData, err := yaml.YAMLToJSONStrict(data)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]interface{}
			// CEL requires integer fields to remain int64, not encoding/json float64.
			if err := kjson.Unmarshal(jsonData, &obj); err != nil {
				t.Fatal(err)
			}
			plural := plurals[obj["kind"].(string)]
			if plural == "" || obj["apiVersion"] != "models.modelmanager.io/v1alpha1" {
				t.Fatal("unexpected example API")
			}
			root := loadSchema(t, plural)
			structural, err := schema.NewStructural(root)
			if err != nil {
				t.Fatal(err)
			}
			defaulting.Default(obj, structural)
			validator, _, err := openapivalidation.NewSchemaValidator(root)
			if err != nil {
				t.Fatal(err)
			}
			if errs := openapivalidation.ValidateCustomResource(field.NewPath("object"), obj, validator); len(errs) != 0 {
				t.Fatalf("example schema: %v", errs)
			}
			celValidator := cel.NewValidator(structural, true, 10000000)
			if errs, _ := celValidator.Validate(context.Background(), field.NewPath("object"), structural, obj, nil, 10000000); len(errs) != 0 {
				t.Fatalf("example CEL: %v", errs)
			}
		})
	}
}

func TestGeneratedCRDs(t *testing.T) {
	for _, plural := range []string{"modelartifacts", "modeldeploys", "modeltests"} {
		t.Run(plural, func(t *testing.T) { loadSchema(t, plural) })
	}
}

func TestRelativePathSchema(t *testing.T) {
	root := loadSchema(t, "modelartifacts")
	spec := root.Properties["spec"]
	p := spec.Properties["modelPath"]
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{".", "model", "sub/model", ".hidden", "foo..bar", "..."} {
		if !re.MatchString(s) {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{"", "/absolute", "../escape", "a/../escape", "a/..", "a\\b", "a//b"} {
		if re.MatchString(s) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestSchemaDefaults(t *testing.T) {
	structural, err := schema.NewStructural(loadSchema(t, "modeltests"))
	if err != nil {
		t.Fatal(err)
	}
	obj := map[string]interface{}{"spec": map[string]interface{}{"deployRef": map[string]interface{}{"name": "model"}}}
	defaulting.Default(obj, structural)
	spec := obj["spec"].(map[string]interface{})
	if spec["mode"] != "Online" {
		t.Fatal("missing mode default")
	}
	timeout := spec["timeout"].(map[string]interface{})
	if timeout["total"] != "60m" || timeout["startup"] != "20m" || timeout["request"] != "2m" {
		t.Fatalf("bad timeout defaults %v", timeout)
	}
	checks := spec["checks"].([]interface{})
	if len(checks) != 1 || checks[0] != "MinimalRequest" {
		t.Fatalf("bad checks defaults %v", checks)
	}
}

func TestCELTransitions(t *testing.T) {
	root := loadSchema(t, "modelartifacts")
	structural, err := schema.NewStructural(root)
	if err != nil {
		t.Fatal(err)
	}
	validator := cel.NewValidator(structural, true, 10000000)
	artifact := func(size, revision string) map[string]interface{} {
		return map[string]interface{}{"spec": map[string]interface{}{"source": map[string]interface{}{"type": "HuggingFace", "repository": "org/model", "revision": revision}, "modelPath": ".", "storage": map[string]interface{}{"size": size, "accessModes": []interface{}{"ReadWriteMany"}}}}
	}
	for _, tc := range []struct {
		name, size, revision string
		valid                bool
	}{{"grow", "2Gi", "main", true}, {"shrink", "512Mi", "main", false}, {"source", "1Gi", "other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			errs, _ := validator.Validate(context.Background(), field.NewPath("object"), structural, artifact(tc.size, tc.revision), artifact("1Gi", "main"), 10000000)
			if (len(errs) == 0) != tc.valid {
				t.Fatalf("valid=%v errors=%v", tc.valid, errs)
			}
		})
	}
	root = loadSchema(t, "modeltests")
	structural, err = schema.NewStructural(root)
	if err != nil {
		t.Fatal(err)
	}
	validator = cel.NewValidator(structural, true, 10000000)
	old := map[string]interface{}{"spec": map[string]interface{}{"deployRef": map[string]interface{}{"name": "deploy"}, "checks": []interface{}{"MinimalRequest"}}, "status": map[string]interface{}{"phase": "Succeeded"}}
	newObj := map[string]interface{}{"spec": old["spec"], "status": map[string]interface{}{"phase": "Failed"}}
	errs, _ := validator.Validate(context.Background(), field.NewPath("object"), structural, newObj, old, 10000000)
	if len(errs) == 0 {
		t.Fatal("terminal status mutation accepted")
	}
	unchangedErrs, _ := validator.Validate(context.Background(), field.NewPath("object"), structural, old, old, 10000000)
	if len(unchangedErrs) > 0 {
		t.Fatalf("unchanged terminal rejected: %v", unchangedErrs)
	}
	newObj = map[string]interface{}{"spec": map[string]interface{}{"deployRef": map[string]interface{}{"name": "other"}, "checks": []interface{}{"MinimalRequest"}}, "status": old["status"]}
	errs, _ = validator.Validate(context.Background(), field.NewPath("object"), structural, newObj, old, 10000000)
	if len(errs) == 0 {
		t.Fatal("test spec mutation accepted")
	}
}
