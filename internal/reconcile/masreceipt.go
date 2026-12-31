package reconcile

import (
	"encoding/asn1"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Every App Store app carries its receipt: a PKCS #7 signed message whose
// content is a set of numbered attributes. Attribute 1 is the app's ID, the
// number in its App Store URL.
const receiptAppID = 1

type receiptAttribute struct {
	Type    int
	Version int
	Value   []byte
}

// receiptAppStoreID reads the app ID from a receipt. It doesn't check the
// signature: it only answers which app this is, as `mas list` does.
func receiptAppStoreID(der []byte) (int64, error) {
	var msg struct {
		Type    asn1.ObjectIdentifier
		Content asn1.RawValue `asn1:"explicit,tag:0"`
	}
	if _, err := asn1.Unmarshal(der, &msg); err != nil {
		return 0, fmt.Errorf("receipt: %w", err)
	}
	// SignedData; what follows the content (certificates, signatures) is
	// left unread.
	var signed asn1.RawValue
	if _, err := asn1.Unmarshal(msg.Content.Bytes, &signed); err != nil {
		return 0, fmt.Errorf("receipt's signed data: %w", err)
	}
	var version int
	rest, err := asn1.Unmarshal(signed.Bytes, &version)
	if err != nil {
		return 0, fmt.Errorf("receipt's version: %w", err)
	}
	var digests asn1.RawValue
	if rest, err = asn1.Unmarshal(rest, &digests); err != nil {
		return 0, fmt.Errorf("receipt's digests: %w", err)
	}
	var content struct {
		Type asn1.ObjectIdentifier
		Data []byte `asn1:"explicit,tag:0"`
	}
	if _, err := asn1.Unmarshal(rest, &content); err != nil {
		return 0, fmt.Errorf("receipt's content: %w", err)
	}
	var attrs []receiptAttribute
	if _, err := asn1.UnmarshalWithParams(content.Data, &attrs, "set"); err != nil {
		return 0, fmt.Errorf("receipt's attributes: %w", err)
	}
	for _, a := range attrs {
		if a.Type != receiptAppID {
			continue
		}
		var id int64
		if _, err := asn1.Unmarshal(a.Value, &id); err != nil {
			return 0, fmt.Errorf("receipt's app ID: %w", err)
		}
		return id, nil
	}
	return 0, errors.New("receipt has no app ID")
}

// hasReceipt reports whether an app in dir, or in a folder in it, has a
// receipt for this app ID. A receipt it can't read is no answer either way,
// so the caller still asks mas before calling an app missing.
func hasReceipt(dir string, appID int64) bool {
	for _, pattern := range []string{"*.app", "*/*.app"} {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern, "Contents/_MASReceipt/receipt"))
		for _, p := range paths {
			der, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if id, err := receiptAppStoreID(der); err == nil && id == appID {
				return true
			}
		}
	}
	return false
}
