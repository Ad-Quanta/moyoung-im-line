package e2ee

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"
)

// EncryptFileData 按 LINE OBS 格式加密媒体，返回密文及其 Base64 密钥材料。
func EncryptFileData(plainData []byte) ([]byte, string, error) {
	keyMaterial := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, keyMaterial); err != nil {
		return nil, "", fmt.Errorf("failed to generate key material: %w", err)
	}
	result, err := encryptFileDataWithKey(plainData, keyMaterial)
	if err != nil {
		return nil, "", err
	}
	return result, base64.StdEncoding.EncodeToString(keyMaterial), nil
}

// EncryptFileDataWithKeyMaterial 使用已有主媒体密钥加密缩略图。
// LINE 官方客户端要求主图和预览图共享同一份 key material。
func EncryptFileDataWithKeyMaterial(plainData []byte, keyMaterialB64 string) ([]byte, error) {
	keyMaterial, err := base64.StdEncoding.DecodeString(keyMaterialB64)
	if err != nil || len(keyMaterial) != 32 {
		return nil, fmt.Errorf("LINE 媒体密钥格式无效")
	}
	return encryptFileDataWithKey(plainData, keyMaterial)
}

func encryptFileDataWithKey(plainData, keyMaterial []byte) ([]byte, error) {
	// 使用 HKDF 派生 32 字节加密密钥、32 字节认证密钥和 12 字节随机数。
	kdf := hkdf.New(sha256.New, keyMaterial, nil, []byte("FileEncryption"))
	derived := make([]byte, 76)
	if _, err := io.ReadFull(kdf, derived); err != nil {
		return nil, fmt.Errorf("failed to derive keys: %w", err)
	}

	encKey := derived[0:32]
	macKey := derived[32:64]
	nonce := derived[64:76]

	// AES-CTR 初始计数器由 12 字节随机数和 4 字节零组成。
	counter := make([]byte, 16)
	copy(counter, nonce)

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	stream := cipher.NewCTR(block, counter)

	encrypted := make([]byte, len(plainData))
	stream.XORKeyStream(encrypted, plainData)

	h := hmac.New(sha256.New, macKey)
	h.Write(encrypted)
	hmacSum := h.Sum(nil)

	// LINE 使用密文拼接 32 字节 HMAC 的媒体格式。
	result := append(encrypted, hmacSum...)

	return result, nil
}

// DecryptFileData 校验 LINE OBS 文件的 HMAC，再解密图片或音频内容。
func DecryptFileData(data []byte, keyMaterialB64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(keyMaterialB64)
	if err != nil || len(key) != 32 || len(data) <= sha256.Size {
		return nil, fmt.Errorf("LINE 媒体密文或密钥格式无效")
	}
	var derived [76]byte
	if _, err := io.ReadFull(hkdf.New(sha256.New, key, nil, []byte("FileEncryption")), derived[:]); err != nil {
		return nil, err
	}
	ciphertext := data[:len(data)-sha256.Size]
	mac := hmac.New(sha256.New, derived[32:64])
	mac.Write(ciphertext)
	if !hmac.Equal(mac.Sum(nil), data[len(ciphertext):]) {
		return nil, fmt.Errorf("LINE 媒体完整性校验失败")
	}
	block, err := aes.NewCipher(derived[:32])
	if err != nil {
		return nil, err
	}
	var counter [aes.BlockSize]byte
	copy(counter[:], derived[64:])
	plain := make([]byte, len(ciphertext))
	cipher.NewCTR(block, counter[:]).XORKeyStream(plain, ciphertext)
	return plain, nil
}
