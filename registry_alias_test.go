package tool

import (
	"fmt"
	"strings"
	"testing"
)

func TestRegistryWireAliases(t *testing.T) {
	r := NewRegistry()
	item := &Tool{Name: "demo.one", Category: CatMCP, Permission: PermApprove}
	r.Register(item)
	r.Register(item)
	if x, ok := r.Get("demo_one"); !ok || x != item {
		t.Fatal("missing alias")
	}
	if err := r.SetPermissionOverride("demo_one", PermDeny); err != nil {
		t.Fatal(err)
	}
	if err := r.Disable("demo_one"); err != nil {
		t.Fatal(err)
	}
	updated := &Tool{Name: "demo.one", Category: CatMCP, Permission: PermAuto}
	if err := r.ReplaceCategory(CatMCP, []*Tool{updated}); err != nil {
		t.Fatal(err)
	}
	if x, ok := r.Get("demo_one"); !ok || x != updated || x.Enabled {
		t.Fatal("stale tool or enabled state")
	}
	if v, err := r.CheckPermission("demo_one"); err != nil || v != PermDeny {
		t.Fatalf("override lost: %v %v", v, err)
	}
	if err := r.ReplaceCategory(CatMCP, []*Tool{{Name: "bad", Category: CatSkill}}); err == nil {
		t.Fatal("bad reload accepted")
	}
	if x, ok := r.Get("demo_one"); !ok || x != updated {
		t.Fatal("failed reload changed alias")
	}
	if err := r.ReplaceCategory(CatMCP, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get("demo_one"); ok {
		t.Fatal("stale after unload")
	}
	r.Register(&Tool{Name: "demo.one", Category: CatMCP, Permission: PermApprove})
	if v, err := r.CheckPermission("demo_one"); err != nil || v != PermApprove {
		t.Fatalf("old override survived: %v %v", v, err)
	}
	r.Unregister("demo_one")
	if r.Count() != 0 {
		t.Fatal("unregister by alias failed")
	}
}

func TestRegistryWireCollision(t *testing.T) {
	for _, names := range [][2]string{{"demo.one", "demo:one"}, {strings.Repeat("a", 64) + "1", strings.Repeat("a", 64) + "2"}} {
		r := NewRegistry()
		wire := ToOpenAIName(names[0])
		first := &Tool{Name: names[0], Permission: PermAuto}
		second := &Tool{Name: names[1], Permission: PermApprove}
		r.Register(first)
		r.Register(second)
		if _, ok := r.Get(wire); ok {
			t.Fatal("ambiguous alias resolved")
		}
		if perm, err := r.CheckPermission(wire); perm != PermDeny || err == nil {
			t.Fatal("ambiguous alias granted")
		}
		if r.SetPermissionOverride(wire, PermAuto) == nil {
			t.Fatal("ambiguous override accepted")
		}
		r.Unregister(wire)
		if r.Count() != 2 {
			t.Fatal("ambiguous unregister removed a tool")
		}
		// An exact internal name stays addressable even if another tool has this alias.
		native := &Tool{Name: wire, Permission: PermDeny}
		r.Register(native)
		if x, ok := r.Get(wire); !ok || x != native {
			t.Fatal("exact name shadowed")
		}
		r.Unregister(wire)
		r.Unregister(names[0])
		if x, ok := r.Get(wire); !ok || x != second {
			t.Fatal("remaining alias not restored")
		}
	}
}

func BenchmarkRegistryWireAliases(b *testing.B) {
	for _, size := range []int{128, 256, 512, 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			r := NewRegistry()
			wire := make([]string, size)
			for i := range wire {
				name := fmt.Sprintf("demo.%04d", i)
				wire[i] = ToOpenAIName(name)
				r.Register(&Tool{Name: name, Permission: PermApprove})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				for _, name := range wire {
					if _, ok := r.Get(name); !ok {
						b.Fatal("missing")
					}
					if perm, err := r.CheckPermission(name); err != nil || perm != PermApprove {
						b.Fatal("permission")
					}
				}
			}
		})
	}
}
