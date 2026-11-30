package serviceexposure

import "testing"

func backend(name string) Backend {
	return Backend{Name: name, Targets: []string{"192.168.49.2:30080"}}
}

func TestMatchPrecedence(t *testing.T) {
	routes := Routes{Hosts: []HostRule{
		{Host: "", Paths: []PathRule{{Path: "/", Backend: backend("catch-all")}}},
		{Host: "*.hello-world.info", Paths: []PathRule{{Path: "/", Backend: backend("wildcard")}}},
		{Host: "hello-world.info", Paths: []PathRule{
			{Path: "/", Backend: backend("root")},
			{Path: "/v2", Backend: backend("v2-prefix")},
			{Path: "/v2", Exact: true, Backend: backend("v2-exact")},
			{Path: "/foo", Backend: backend("foo")},
		}},
		{Host: "*.foo.com", Paths: []PathRule{{Path: "/", Backend: backend("foo-wildcard")}}},
		{Host: "nopath.info", Paths: []PathRule{{Path: "/only", Exact: true, Backend: backend("only")}}},
	}}
	cases := []struct {
		host, path, want string
		ok               bool
	}{
		{"hello-world.info", "/", "root", true},
		{"web.hello-world.info", "/", "wildcard", true},
		{"other.info", "/", "catch-all", true},
		{"hello-world.info", "/v2", "v2-exact", true},
		{"hello-world.info", "/v2/x", "v2-prefix", true},
		{"hello-world.info", "/foo", "foo", true},
		{"hello-world.info", "/foo/bar", "foo", true},
		{"hello-world.info", "/foobar", "root", true},
		{"a.foo.com", "/", "foo-wildcard", true},
		{"foo.com", "/", "catch-all", true},
		{"a.b.foo.com", "/", "catch-all", true},
		{"nopath.info", "/else", "", false},
	}
	for _, c := range cases {
		got, ok := routes.Match(c.host, c.path)
		if ok != c.ok || got.Name != c.want {
			t.Errorf("Match(%q, %q) = %q, %v; want %q, %v", c.host, c.path, got.Name, ok, c.want, c.ok)
		}
	}
	def := backend("default")
	routes.Default = &def
	if got, ok := routes.Match("nopath.info", "/else"); !ok || got.Name != "default" {
		t.Fatalf("unmatched path with default = %q, %v", got.Name, ok)
	}
}

func TestMatchHostIgnoresPortAndCase(t *testing.T) {
	routes := Routes{Hosts: []HostRule{{Host: "hello-world.info", Paths: []PathRule{{Path: "/", Backend: backend("web")}}}}}
	for _, host := range []string{"Hello-World.info:8080", "HELLO-WORLD.INFO", "hello-world.info:80"} {
		if got, ok := routes.Match(host, "/"); !ok || got.Name != "web" {
			t.Errorf("Match(%q) = %q, %v", host, got.Name, ok)
		}
	}
	if _, ok := routes.Match("127.0.0.1:31000", "/"); ok {
		t.Fatal("an address without a matching rule must not match")
	}
}
