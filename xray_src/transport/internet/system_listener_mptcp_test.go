package internet

import (
	"net"
	"testing"
)

func TestConfigureListenerMPTCP(t *testing.T) {
	t.Setenv("GODEBUG", "multipathtcplisten=1")
	for _, tc := range []struct {
		name   string
		config *SocketConfig
		want   bool
	}{
		{"nil", nil, false},
		{"default", &SocketConfig{}, false},
		{"explicit", &SocketConfig{TcpMptcp: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lc net.ListenConfig
			configureListenerMPTCP(&lc, tc.config)
			if got := lc.MultipathTCP(); got != tc.want {
				t.Fatalf("MultipathTCP() = %v, want %v", got, tc.want)
			}
		})
	}
}
