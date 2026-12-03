package lima

import "testing"

func TestParseListFiltersByPrefix(t *testing.T) {
	c := New()
	raw := []byte(`{"name":"kaas-my-app","status":"Running","arch":"aarch64","cpus":4,"memory":8589934592,"disk":68719476736}
{"name":"default","status":"Stopped","arch":"aarch64","cpus":4}
{"name":"colima-other","status":"Running","arch":"aarch64","cpus":2}
`)
	list, err := c.parseList(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "my-app" || list[0].Status != "Running" {
		t.Fatalf("unexpected parsed instances: %+v", list)
	}
}
