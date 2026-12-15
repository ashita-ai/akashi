package api

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The route inventory can be complete while a client generator still fails
// because one of the request or response schemas points to a missing component.
func TestEmbeddedComponentReferences(t *testing.T) {
	var spec map[string]any
	if err := yaml.Unmarshal(OpenAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	unescape := strings.NewReplacer("~1", "/", "~0", "~")
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/") {
				var target any = spec
				for _, key := range strings.Split(ref[2:], "/") {
					object, _ := target.(map[string]any)
					target = object[unescape.Replace(key)]
					if target == nil {
						t.Errorf("unresolved component reference %q", ref)
						break
					}
				}
			}
			for _, child := range v {
				visit(child)
			}
		case []any:
			for _, child := range v {
				visit(child)
			}
		}
	}
	visit(spec)
}
