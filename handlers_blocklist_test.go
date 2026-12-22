package main

import "testing"

func TestParseDirectUserForBlocklist(t *testing.T) {
	for raw, want := range map[string]string{
		"5491155554445":                "5491155554445@s.whatsapp.net",
		"+5491155554445":               "5491155554445@s.whatsapp.net",
		"5491155554445@s.whatsapp.net": "5491155554445@s.whatsapp.net",
		"5491155554445@c.us":           "5491155554445@s.whatsapp.net",
		"456@lid":                      "456@lid",
		"456:2@lid":                    "456@lid",
		"456@g.us":                     "",
		"456@bot":                      "",
		"456@lid@other":                "",
		"abc@lid":                      "",
		"456:65536@lid":                "",
	} {
		got, ok := parseDirectUser(raw)
		if ok != (want != "") || got.String() != want {
			t.Errorf("%q got %q, %t, want %q", raw, got, ok, want)
		}
	}
}
