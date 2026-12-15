package converter

import "testing"

func TestRTLNumericVisualRun(t *testing.T) {
	// Raw visual order is: reversed "کانال", numeric span, reversed
	// "رله", then reversed "ماژول". These synthetic variants exercise
	// both digit encodings and a decimal without changing the source data.
	prefix := "\xd3\xa1\xd8\xa1\xd0 "
	suffix := "\xdb\xd4\xb6 \xd3\xd9\xb8\xa1\xd6"
	for _, tc := range []struct{ raw, want string }{
		{"12", "12"},
		{"\xf4\xf5", "12"},
		{"12.5", "12.5"},
		{"\xf4\xf5.\xf8", "12.5"},
	} {
		got := Patris2FaWithRTL(prefix+tc.raw+suffix, true)
		if want := "ماژول رله " + tc.want + " کانال"; got != want {
			t.Errorf("numeric run %q: got %q; want %q", tc.raw, got, want)
		}
	}
}

func TestNumericPersianTextIsNotMixedLatin(t *testing.T) {
	for _, value := range []string{"ماژول 4رله کانال", "ماژول ۴رله کانال", "ماژول ٤رله کانال", "ماژول 4.5 کانال", "ماژول (۴) کانال"} {
		if got := ConvertLTRVisualToRTL(value); got != value {
			t.Errorf("already decoded Persian %q was reordered to %q", value, got)
		}
	}
}
