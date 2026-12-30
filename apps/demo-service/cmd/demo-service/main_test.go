package main

import "testing"

func TestLoopbackURL(t *testing.T) {
	tests := []struct {
		addr    string
		want    string
		wantErr bool
	}{
		{addr: ":8082", want: "http://127.0.0.1:8082/healthz"},
		{addr: "0.0.0.0:8082", want: "http://127.0.0.1:8082/healthz"},
		{addr: "localhost:9000", want: "http://localhost:9000/healthz"},
		{addr: "8082", wantErr: true},
	}
	for _, tt := range tests {
		got, err := loopbackURL(tt.addr, "/healthz")
		if (err != nil) != tt.wantErr {
			t.Errorf("loopbackURL(%q) error = %v, wantErr %v", tt.addr, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("loopbackURL(%q) = %q, want %q", tt.addr, got, tt.want)
		}
	}
}

func TestParseFaultArgs(t *testing.T) {
	tests := []struct {
		args []string
		want float64
		ok   bool
	}{
		{args: []string{"off"}, want: 0, ok: true},
		{args: []string{"error_rate=0.2"}, want: 0.2, ok: true},
		{args: []string{"error_rate=2"}, want: 2, ok: true}, // the server rejects it, naming the range
		{args: []string{"error_rate="}},
		{args: []string{"error_rate=lots"}},
		{args: []string{"latency=2s"}},
		{args: nil},
		{args: []string{"off", "now"}},
	}
	for _, tt := range tests {
		got, ok := parseFaultArgs(tt.args)
		if ok != tt.ok || got != tt.want {
			t.Errorf("parseFaultArgs(%q) = %v, %v; want %v, %v", tt.args, got, ok, tt.want, tt.ok)
		}
	}
}
