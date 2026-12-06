package main

import (
	"strings"
	"testing"
)

func TestMerchantRebillsCommandRefusesLoudly(t *testing.T) {
	t.Setenv("PUBLIC_URL", "")
	for _, args := range [][]string{
		{"merchant", "rebills", "hold", "--merchant", "alpha", "--by", "ops", "--reason", "incident"},
		{"merchant", "rebills", "release", "--all-merchants", "--by", "ops", "--reason", "resolved"},
		{"merchant", "rebills"},
		{"--config", "/nonexistent/config.yaml", "merchant", "rebills", "hold", "--all-merchants"},
	} {
		cmd := newRootCmd()
		cmd.SetArgs(args)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		if err == nil {
			t.Fatalf("args=%v: expected retired command error, got nil", args)
		}
		for _, want := range []string{
			"`openrails merchant rebills` was retired",
			"openrails merchant writes limited",
			"openrails merchant writes full",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("args=%v: error %q missing %q", args, err.Error(), want)
			}
		}
	}
}
