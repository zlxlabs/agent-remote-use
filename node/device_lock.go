package node

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

func isLockedWTS(state, flags uint32) bool {
	return state == wtsActiveState && flags == 0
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
