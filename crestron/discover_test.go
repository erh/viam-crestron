package crestron

import "testing"

func TestParseDiscoveryReply(t *testing.T) {
	b := make([]byte, 266+64)
	b[0] = 0x15
	copy(b[10:], "CP4R-00107F")
	copy(b[266:], "CP4-R Cntrl Eng [v2.8000.00056]")
	host, desc, ok := parseDiscoveryReply(b)
	if !ok || host != "CP4R-00107F" || desc != "CP4-R Cntrl Eng [v2.8000.00056]" {
		t.Fatalf("got %q %q %v", host, desc, ok)
	}
	if !likelyHome(Device{Hostname: host, Description: desc}) {
		t.Fatal("CP4-R should look like a Crestron Home processor")
	}
	if _, _, ok := parseDiscoveryReply(discoveryProbe()); ok {
		t.Fatal("our own probe (0x14) must not parse as a reply")
	}
}
