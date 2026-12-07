package main

import (
	"strings"
	"testing"
)

// Kong 3.x 的 path schema 只接受 `/`（前缀）或 `~/`（正则）开头，`~^/` 会让网关拒绝加载配置。
func TestBoundaryKongPath_whenRegex_thenStartsWithTildeSlash(t *testing.T) {
	cases := map[string][2]string{
		"public wildcard":  {"/api/cms", "/public/*"},
		"absolute rel":     {"/api/users", "/api/users/account"},
		"segment wildcard": {"/api/demo", "/public/*/items"},
	}
	for name, in := range cases {
		got := boundaryKongPath(in[0], in[1])
		if !strings.HasPrefix(got, "~/") {
			t.Errorf("%s: %q must start with ~/ for Kong 3.x", name, got)
		}
	}
	if got := boundaryKongPath("/api/cms", "/public/*"); got != "~/api/cms/public(/.*)?$" {
		t.Errorf("unexpected regex path: %q", got)
	}
}
