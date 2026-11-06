package node

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

func isLockedWTS(state, flags uint32) bool {
	return state == wtsActiveState && flags == 0
}

// WTSINFOEXW.Data starts at offset 8 because LARGE_INTEGER in WTSINFOEX_LEVEL1_W
// requires 8-byte alignment. A Windows 10 device returned level=1 sid=1 state=4
// flags=0 in a 232-byte buffer, matching this layout.
func parseWTSInfoEx(raw []byte, sid uint32) (state, flags uint32, err error) {
	if len(raw) < 20 {
		return 0, 0, errors.New("wts session info ex: short read")
	}
	level := binary.LittleEndian.Uint32(raw[0:4])
	if level != 1 {
		return 0, 0, fmt.Errorf("wts session info ex: level %d, want 1", level)
	}
	gotSID := binary.LittleEndian.Uint32(raw[8:12])
	if gotSID != sid {
		return 0, 0, fmt.Errorf("wts session info ex: session id %d, want %d", gotSID, sid)
	}
	return binary.LittleEndian.Uint32(raw[12:16]), binary.LittleEndian.Uint32(raw[16:20]), nil
}

func parseConsoleLocked(plist []byte) (bool, error) {
	decoder := xml.NewDecoder(bytes.NewReader(plist))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return false, errors.New("IOConsoleLocked key missing")
		}
		if err != nil {
			return false, err
		}
		keyStart, ok := token.(xml.StartElement)
		if !ok || keyStart.Name.Local != "key" {
			continue
		}
		var key string
		if err := decoder.DecodeElement(&key, &keyStart); err != nil {
			return false, err
		}
		if key != "IOConsoleLocked" {
			continue
		}
		for {
			token, err = decoder.Token()
			if err != nil {
				return false, err
			}
			if text, ok := token.(xml.CharData); ok && strings.TrimSpace(string(text)) == "" {
				continue
			}
			value, ok := token.(xml.StartElement)
			if !ok || (value.Name.Local != "true" && value.Name.Local != "false") {
				return false, errors.New("IOConsoleLocked value is not a plist boolean")
			}
			return value.Name.Local == "true", nil
		}
	}
}
