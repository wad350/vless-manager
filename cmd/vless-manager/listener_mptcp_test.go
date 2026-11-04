package main

import "testing"

func TestManagerListenerDisablesMPTCP(t *testing.T) {
	t.Setenv("GODEBUG", "multipathtcplisten=1")
	config := managerListenConfig()
	if config.MultipathTCP() {
		t.Fatal("management listener must not inherit the MPTCP default")
	}
}
