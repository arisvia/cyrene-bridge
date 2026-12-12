package panel

import (
	"encoding/base64"
	"encoding/binary"
	"net/http"
)

// icon48PNGBase64 is the 48x48 Cyrene Bridge app icon (PNG), served at
// /favicon.ico (wrapped in a PNG-in-ICO container) and /icon.png so MCP hosts
// such as Gemini Web display a crisp icon instead of a broken image.
const icon48PNGBase64 = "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"

var (
	iconPNGBytes []byte
	iconICOBytes []byte
)

func init() {
	png, err := base64.StdEncoding.DecodeString(icon48PNGBase64)
	if err != nil {
		return
	}
	iconPNGBytes = png

	// Wrap the 48x48 PNG in a standard 22-byte ICO container (ICONDIR + ICONDIRENTRY).
	ico := make([]byte, 22+len(png))
	binary.LittleEndian.PutUint16(ico[0:2], 0)                  // reserved
	binary.LittleEndian.PutUint16(ico[2:4], 1)                  // type: icon
	binary.LittleEndian.PutUint16(ico[4:6], 1)                  // image count
	ico[6] = 48                                                 // width
	ico[7] = 48                                                 // height
	ico[8] = 0                                                  // color palette
	ico[9] = 0                                                  // reserved
	binary.LittleEndian.PutUint16(ico[10:12], 1)                // color planes
	binary.LittleEndian.PutUint16(ico[12:14], 32)               // bits per pixel
	binary.LittleEndian.PutUint32(ico[14:18], uint32(len(png))) // image data size
	binary.LittleEndian.PutUint32(ico[18:22], 22)               // offset to PNG data
	copy(ico[22:], png)
	iconICOBytes = ico
}

// ServeFavicon serves the Cyrene Bridge icon as /favicon.ico.
func ServeFavicon(w http.ResponseWriter, _ *http.Request) {
	if len(iconICOBytes) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(iconICOBytes)
}

// ServeIconPNG serves the Cyrene Bridge icon as /icon.png.
func ServeIconPNG(w http.ResponseWriter, _ *http.Request) {
	if len(iconPNGBytes) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(iconPNGBytes)
}
