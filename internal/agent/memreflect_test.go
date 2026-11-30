package agent

import (
	"testing"

	"github.com/toomajnistam/sark/internal/store"
)

type fakeMem struct {
	m    map[int64]string
	next int64
}

func (f *fakeMem) SaveMemory(x *store.Memory) error {
	if x.ID == 0 {
		f.next++
		x.ID = f.next
	}
	f.m[x.ID] = x.Text
	return nil
}
func (f *fakeMem) DeleteMemory(id int64) error { delete(f.m, id); return nil }
func (f *fakeMem) ListMemories() ([]store.Memory, error) {
	var out []store.Memory
	for id, t := range f.m {
		out = append(out, store.Memory{ID: id, Text: t})
	}
	return out, nil
}

func TestApplyMemoryJSON(t *testing.T) {
	f := &fakeMem{m: map[int64]string{1: "old", 2: "wrong"}, next: 2}
	out := "Sure:\n```json\n{\"add\":[\"کاربر فارسی می‌نویسد\",\"his password is hunter2\"],\"update\":[{\"id\":1,\"text\":\"new\"},{\"id\":9,\"text\":\"x\"}],\"delete\":[2,7]}\n```"
	n := applyMemoryJSON(f, 5, out, 2)
	if n != 3 || f.m[1] != "new" || len(f.m) != 2 {
		t.Fatalf("n=%d m=%v", n, f.m)
	}
	if applyMemoryJSON(f, 5, "nothing here", 2) != 0 {
		t.Fatal("non-json applied")
	}
}
