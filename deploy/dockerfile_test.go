package deploy

import (
	"os"
	"regexp"
	"testing"
)

// TestDockerfileGoMatchesGoMod: the container's build stage uses the Go
// version go.mod requires. The image builds with GOTOOLCHAIN=local, so an
// older image fails `go mod download`, and CI builds the image only on main.
func TestDockerfileGoMatchesGoMod(t *testing.T) {
	read := func(path string, re *regexp.Regexp) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := re.FindSubmatch(b)
		if m == nil {
			t.Fatalf("%s: no match for %s", path, re)
		}
		return string(m[1])
	}
	mod := read("../go.mod", regexp.MustCompile(`(?m)^go (\S+)$`))
	image := read("Dockerfile", regexp.MustCompile(`(?m)^FROM golang:(\S+) AS build$`))
	if image != mod {
		t.Fatalf("Dockerfile builds with golang:%s, go.mod requires go %s", image, mod)
	}
}
