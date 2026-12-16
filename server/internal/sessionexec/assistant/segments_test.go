package assistant

import "testing"

func TestRetireWhileRestoring(t *testing.T) {
	var s Segments
	done, ok := s.Restore("a")
	if !ok {
		t.Fatal("restore blocked")
	}
	if _, ok := s.Retire("a"); ok {
		t.Fatal("retired during restore")
	}
	second, ok := s.Restore("a")
	if !ok {
		t.Fatal("active segment rejected concurrent restore")
	}
	done()
	second()
	retire, ok := s.Retire("a")
	if !ok {
		t.Fatal("retirement blocked")
	}
	defer retire()
	if _, ok := s.Restore("a"); ok {
		t.Fatal("restore raced retirement")
	}
	if !s.Start("op") || s.Start("op") {
		t.Fatal("repeated an unconfirmed start")
	}
	s.Record("a", "first")
	snapshot := s.Snapshot()
	s.Record("a", "second")
	if !s.Accepted("a", "second") || len(snapshot["a"]) != 1 {
		t.Fatal("unstable receipt snapshot")
	}
}

func TestReapedProcessCannotUnregisterReplacement(t *testing.T) {
	var d Processes[int]
	d.Register("id", "first", 1)
	d.Register("id", "second", 2)
	if d.Forget("id", "first", 1) || d.Provisional("first") != 0 || d.Session("id") != 2 {
		t.Fatal("late process exit lost the new session")
	}
	held := d.Drain()
	d.Register("id", "third", 3)
	if held["id"] != 2 || d.Session("id") != 3 || len(d.byKey) != 1 {
		t.Fatal("directory ownership leaked across adoption")
	}
}
