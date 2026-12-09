package model

import (
	"reflect"
	"testing"
	"time"
)

// Access keys survive their encoding, with a key never used and a key
// whose creation is not known, and a part that can't be read is left out.
func TestAccessKeysRoundTrip(t *testing.T) {
	created := time.Date(2024, 11, 6, 10, 20, 30, 0, time.UTC)
	keys := []AccessKey{
		{Slot: 2, Active: false, Created: created.Add(24 * time.Hour)},
		{Slot: 1, Active: true, Created: created, LastUsed: created.Add(700 * 24 * time.Hour)},
	}
	encoded := EncodeAccessKeys(keys)
	if encoded != "1:active:2024-11-06T10:20:30Z:2026-10-07T10:20:30Z;2:inactive:2024-11-07T10:20:30Z:-" {
		t.Fatalf("encoded %q", encoded)
	}
	want := []AccessKey{keys[1], keys[0]}
	if got := DecodeAccessKeys(encoded); !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v; want %+v", got, want)
	}
	if got := DecodeAccessKeys("3:active:-:-;x:active:-:-;1:on:-:-;2:active:2024-11-06T10:20:30Z"); len(got) != 1 || got[0].Slot != 3 || !got[0].Created.IsZero() {
		t.Fatalf("decoded %+v; want only the readable key 3", got)
	}
}
