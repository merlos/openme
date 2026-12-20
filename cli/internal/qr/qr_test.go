package qr

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGeneratePNGAndOmitPrivateKey(t *testing.T) {
	payload := &Payload{
		ProfileName:   "home",
		ServerHost:    "server.example.com",
		ServerUDPPort: 54154,
		ServerPubKey:  "server-key",
		ClientPrivKey: "client-private",
		ClientPubKey:  "client-public",
	}
	path := filepath.Join(t.TempDir(), "profile.png")
	if err := Generate(payload, &GenerateOptions{OutputPath: path, OmitPrivateKey: true, Size: 128}); err != nil {
		t.Fatalf("Generate PNG: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("QR PNG is empty")
	}
	if payload.ClientPrivKey != "client-private" {
		t.Fatal("Generate mutated the caller's payload")
	}
}

func TestGenerateASCIIAndDefaultOptions(t *testing.T) {
	payload := &Payload{ProfileName: "default", ServerHost: "localhost", ServerUDPPort: 54154}
	if err := Generate(payload, nil); err != nil {
		t.Fatalf("Generate ASCII: %v", err)
	}
}

func TestGenerateErrorPaths(t *testing.T) {
	payload := &Payload{ProfileName: "default", ServerHost: "localhost", ServerUDPPort: 54154}
	if err := Generate(payload, &GenerateOptions{OutputPath: filepath.Join(t.TempDir(), "missing", "qr.png")}); err == nil {
		t.Fatal("writing to missing directory should fail")
	}
}

func TestGenerateInvalidRecoveryAndSize(t *testing.T) {
	payload := &Payload{ProfileName: "default", ServerHost: "localhost", ServerUDPPort: 54154}
	if err := Generate(payload, &GenerateOptions{Size: -1, RecoveryLevel: -1}); err == nil {
		t.Fatal("invalid QR size/recovery should fail")
	}
}
