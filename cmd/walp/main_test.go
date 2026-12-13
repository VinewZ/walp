package main

import "testing"

func TestRunRejectsWrongArgCount(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"a.png", "b.png"}} {
		if err := run(args); err == nil {
			t.Errorf("run(%v): want usage error, got nil", args)
		}
	}
	if err := run([]string{"--help"}); err != nil {
		t.Errorf("run(--help): want nil, got %v", err)
	}
}
