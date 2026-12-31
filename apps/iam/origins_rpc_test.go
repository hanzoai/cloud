package iam

import (
	"slices"
	"testing"
)

func TestAnAppsOriginsAreItsRedirectAddresses(t *testing.T) {
	got := originsOf([]string{
		"https://portal.acme.example/auth/callback", "https://portal.acme.example/", "http://127.0.0.1:9641/next/",
		"http://acme.example/cb", "myapp://callback", "not a url", "https://*.acme.example/cb",
	})
	want := []string{"https://portal.acme.example", "http://127.0.0.1:9641"}
	if !slices.Equal(got, want) {
		t.Fatalf("origins = %v, want %v", got, want)
	}
}
