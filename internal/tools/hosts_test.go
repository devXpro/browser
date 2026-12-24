package tools

import "testing"

// SR1 L9: addresses inside the server are refused, private ranges and ordinary sites are not.
func TestInternalAddresses(t *testing.T) {
	self := []string{"main-7f3a", "198.51.100.20"}
	for _, u := range []string{
		"http://localhost/", "https://LOCALHOST./x", "http://admin.localhost:8080/", "http://127.0.0.1/",
		"http://127.12.0.1/", "http://[::1]/", "http://0.0.0.0/", "http://[::]/", "http://169.254.169.254/latest/",
		"http://[fe80::1%25eth0]/", "http://2130706433/", "http://0x7f.1/", "http://0177.0.0.1/", "http://127.1/",
		"http://[::ffff:127.0.0.1]/", "http://main-7f3a:8080/healthz", "https://198.51.100.20/", "http://224.0.0.251/",
	} {
		if !internalURL(u, self) {
			t.Errorf("%s was not refused", u)
		}
	}
	for _, u := range []string{
		"https://example.com/", "http://192.168.1.1/", "http://10.0.0.138/", "http://172.16.0.1/",
		"https://203.0.113.9/", "https://shop.example.co.uk/", "http://router.example/", "https://1.example/",
	} {
		if internalURL(u, self) {
			t.Errorf("%s was refused", u)
		}
	}
}
