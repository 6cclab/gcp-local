package local

import "testing"

func TestIsLocalURL(t *testing.T) {
	for _, u := range []string{
		"http://localhost:9001", "http://LOCALHOST:9001", "http://127.0.0.1:9001", "http://127.1.2.3:1",
		"http://[::1]:9001", "http://0.0.0.0:9001", "http://dev.localhost:80",
	} {
		if !IsLocalURL(u) {
			t.Errorf("%s isn't local?", u)
		}
	}
	for _, u := range []string{
		"", "localhost:9001", "https://localhost:9001", "https://storage.googleapis.com", "http://storage.googleapis.com",
		"http://10.0.0.5:9001", "http://localhost.evil.com:9001", "http://evil.com/localhost", "http://127.0.0.1.evil.com", "ftp://localhost", "://bad",
	} {
		if IsLocalURL(u) {
			t.Errorf("%s is local?", u)
		}
	}
}

func TestIsLocalHost(t *testing.T) {
	for _, h := range []string{"localhost", "LocalHost", "shop.localhost", "127.0.0.1", "127.9.9.9", "::1", "[::1]", "0.0.0.0"} {
		if !IsLocalHost(h) {
			t.Errorf("%s isn't local?", h)
		}
	}
	for _, h := range []string{"", "example.com", "localhost.example.com", "10.0.0.5", "192.168.1.1", "hooks.slack.com", "127.0.0.1.example.com"} {
		if IsLocalHost(h) {
			t.Errorf("%s is local?", h)
		}
	}
}
