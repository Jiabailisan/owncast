package webrtc

import "testing"

func TestFanoutShardCount(t *testing.T) {
	cases := []struct{ bindings, procs, want int }{
		{bindings: 16, procs: 8, want: 2},
		{bindings: 20, procs: 8, want: 2},
		{bindings: 64, procs: 8, want: 8},
		{bindings: 500, procs: 8, want: 8},
		{bindings: 64, procs: 1, want: 1},
		{bindings: 3, procs: 8, want: 1},
	}
	for _, tc := range cases {
		if got := fanoutShardCount(tc.bindings, tc.procs); got != tc.want {
			t.Fatalf("fanoutShardCount(%d, %d) = %d, want %d", tc.bindings, tc.procs, got, tc.want)
		}
	}
}
