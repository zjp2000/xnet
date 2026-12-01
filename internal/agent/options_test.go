package agent

import "testing"

func TestValidateSupportedModes(t *testing.T) {
	for _, tt := range []struct {
		kind, mode string
		supported  bool
	}{
		{"macvlan", "bridge", true},
		{"macvlan", "vepa", false},
		{"macvlan", "passthru", false},
		{"macvlan", "private", false},
		{"ipvlan", "l2", true},
		{"ipvlan", "l3s", true},
		{"ipvlan", "l3", false},
		{"ipvlan", "bridge", false},
	} {
		t.Run(tt.kind+"/"+tt.mode, func(t *testing.T) {
			var opts Options
			opts.Config.Master.Type, opts.Config.Master.Mode, opts.Config.Master.Master = tt.kind, tt.mode, "eth0"
			if err := opts.validateAndDefault(); (err == nil) != tt.supported {
				t.Fatalf("validateAndDefault() = %v, want supported = %v", err, tt.supported)
			}
		})
	}
}
