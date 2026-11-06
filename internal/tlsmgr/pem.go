package tlsmgr

import "encoding/pem"

// pemEncode DER → PEM 文本（tlsmgr_test.go 使用）。
func pemEncode(blockType string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}))
}
