package v2

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestVersion checks that the version in version.go and the image tag in kustomization.yaml are the version
// in /TAG, which the release workflow releases.
func TestVersion(t *testing.T) {
	data, err := os.ReadFile("../TAG")
	if err != nil {
		t.Fatal(err)
	}
	tag := strings.TrimSpace(string(data))

	if version != tag {
		t.Errorf("version.go has %q, but TAG has %q", version, tag)
	}

	data, err = os.ReadFile("kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Images []struct {
			Name   string `json:"name"`
			NewTag string `json:"newTag"`
		} `json:"images"`
	}
	if err := yaml.Unmarshal(data, &k); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, img := range k.Images {
		if img.Name != "coil" {
			continue
		}
		found = true
		if img.NewTag != tag {
			t.Errorf("kustomization.yaml has newTag %q for coil, but TAG has %q", img.NewTag, tag)
		}
	}
	if !found {
		t.Error("kustomization.yaml has no image coil")
	}
}
