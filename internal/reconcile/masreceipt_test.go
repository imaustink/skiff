package reconcile

import (
	"encoding/asn1"
	"os"
	"path/filepath"
	"testing"
)

func der(t *testing.T, v any, params string) []byte {
	t.Helper()
	b, err := asn1.MarshalWithParams(v, params)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func wrap(t *testing.T, class, tag int, parts ...[]byte) []byte {
	t.Helper()
	var body []byte
	for _, p := range parts {
		body = append(body, p...)
	}
	return der(t, asn1.RawValue{Class: class, Tag: tag, IsCompound: true, Bytes: body}, "")
}

// receipt builds one laid out like the App Store's, trailing certificates
// and signatures included.
func receipt(t *testing.T, attrs ...receiptAttribute) []byte {
	t.Helper()
	const universal, context = asn1.ClassUniversal, asn1.ClassContextSpecific
	data := asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	signedData := asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	content := wrap(t, universal, asn1.TagSequence, der(t, data, ""),
		wrap(t, context, 0, der(t, der(t, attrs, "set"), "")))
	signed := wrap(t, universal, asn1.TagSequence, der(t, 1, ""),
		wrap(t, universal, asn1.TagSet), content,
		wrap(t, context, 0, der(t, "certificates", "")), wrap(t, universal, asn1.TagSet))
	return wrap(t, universal, asn1.TagSequence, der(t, signedData, ""), wrap(t, context, 0, signed))
}

func appReceipt(t *testing.T, id int64) []byte {
	t.Helper()
	return receipt(t,
		receiptAttribute{2, 1, der(t, "com.example.app", "utf8")},
		receiptAttribute{0, 1, []byte{0xff, 0x00}}, // opaque, as some are
		receiptAttribute{receiptAppID, 1, der(t, id, "")})
}

func TestReceiptAppStoreID(t *testing.T) {
	// The second doesn't fit in 32 bits: new IDs are ten digits.
	for _, want := range []int64{497799835, 6448311069} {
		if got, err := receiptAppStoreID(appReceipt(t, want)); err != nil || got != want {
			t.Errorf("got %d, %v; want %d", got, err, want)
		}
	}
	good := appReceipt(t, 497799835)
	for name, b := range map[string][]byte{
		"empty":     nil,
		"garbage":   []byte("not a receipt"),
		"truncated": good[:len(good)/2],
		"no app ID": receipt(t, receiptAttribute{2, 1, der(t, "com.example.app", "utf8")}),
		"bad ID":    receipt(t, receiptAttribute{receiptAppID, 1, []byte{0xff}}),
	} {
		if id, err := receiptAppStoreID(b); err == nil {
			t.Errorf("%s: read as %d", name, id)
		}
	}
}

func TestHasReceipt(t *testing.T) {
	dir := t.TempDir()
	put := func(app string, b []byte) {
		t.Helper()
		d := filepath.Join(dir, app, "Contents/_MASReceipt")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "receipt"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("Broken.app", []byte("not a receipt")) // must not hide the others
	put("GIPHY CAPTURE.app", appReceipt(t, 668208984))
	put("Work/Xcode.app", appReceipt(t, 497799835))
	if err := os.MkdirAll(filepath.Join(dir, "Slack.app/Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{668208984: true, 497799835: true, 1: false} {
		if got := hasReceipt(dir, id); got != want {
			t.Errorf("hasReceipt(%d) = %v", id, got)
		}
	}
}
