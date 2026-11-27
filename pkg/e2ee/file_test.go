package e2ee

import (
	"bytes"
	"testing"
)

// 验证 LINE 媒体加密可往返，并拒绝被篡改的密文。
func TestFileEncryptionRoundTrip(t *testing.T) {
	source := []byte("line inbox media")
	encrypted, key, err := EncryptFileData(source)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecryptFileData(encrypted, key)
	if err != nil || !bytes.Equal(got, source) {
		t.Fatalf("round trip got=%q err=%v", got, err)
	}
	encrypted[0] ^= 1
	if _, err := DecryptFileData(encrypted, key); err == nil {
		t.Fatal("篡改媒体未被拒绝")
	}
}
