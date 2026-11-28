package main

import (
	"runtime"
	"testing"
)

func TestBuildInfo(t *testing.T) {
	origVersion, origCommit := version, commit
	t.Cleanup(func() { version, commit = origVersion, origCommit })

	platform := runtime.GOOS + "/" + runtime.GOARCH
	cases := []struct {
		name    string
		version string
		commit  string
		want    string
	}{
		{name: "release tag with commit", version: "v2.1.0", commit: "abc1234", want: "v2.1.0 (abc1234) " + platform},
		{name: "tag without commit", version: "v2.1.0", commit: "", want: "v2.1.0 " + platform},
		{name: "local build", version: "dev", commit: "", want: "dev " + platform},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			version, commit = c.version, c.commit
			if got := buildInfo(); got != c.want {
				t.Fatalf("buildInfo() = %q, want %q", got, c.want)
			}
		})
	}
}
