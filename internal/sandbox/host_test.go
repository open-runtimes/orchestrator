package sandbox

import (
	"strconv"
	"strings"
	"testing"
)

// The strongest available check on a wire format: everything the writer emits,
// the reader reads back. No cluster, no daemon, no proxy.
func TestAddressing_RoundTrip(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "sandboxes.example.com", Scheme: "https"}

	for _, port := range []int{0, 3000, 5173, 65535} {
		host := addr.Host("tok3n", port)
		token, gotPort, ok := addr.Resolve(host)
		if !ok {
			t.Fatalf("port %d: %q did not resolve", port, host)
		}
		if token != "tok3n" {
			t.Errorf("port %d: token: got %q", port, token)
		}
		want := ""
		if port != 0 {
			want = strconv.Itoa(port)
		}
		if gotPort != want {
			t.Errorf("port %d: want %q, got %q", port, want, gotPort)
		}
	}
}

func TestAddressing_ResolveRejectsWhatIsNotASandbox(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "localhost"}

	tests := []struct {
		name string
		host string
	}{
		// The one that matters: on the shared Docker listener both data planes
		// hear the same domain, so a deployment host must not read as a token —
		// trimming the prefix instead of requiring it swallowed these.
		{"a deployment host under the same domain", "myapp.localhost"},
		{"another domain entirely", "s-abc.example.com"},
		{"no domain at all", "s-abc"},
		{"the prefix and nothing else", "s-.localhost"},
		{"an empty host", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if token, _, ok := addr.Resolve(tt.host); ok {
				t.Errorf("%q resolved to token %q", tt.host, token)
			}
		})
	}
}

func TestAddressing_ResolveNormalizes(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "sandboxes.example.com"}

	// A Host header carries the port the client dialled, and DNS is
	// case-insensitive; neither changes which sandbox is addressed.
	for _, host := range []string{
		"s-abc.sandboxes.example.com",
		"s-abc.sandboxes.example.com:8081",
		"s-abc.SANDBOXES.EXAMPLE.COM",
		"S-ABC.sandboxes.example.com",
	} {
		token, _, ok := addr.Resolve(host)
		if !ok || token != "abc" {
			t.Errorf("%q: got token %q, ok %v", host, token, ok)
		}
	}
}

func TestAddressing_HyphensAreOnlyPortsWhenTheyAre(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "localhost"}

	// A trailing word is part of the token, not a port.
	token, port, ok := addr.Resolve("s-abc-dev.localhost")
	if !ok || token != "abc-dev" || port != "" {
		t.Errorf("got token %q port %q ok %v", token, port, ok)
	}
	// Neither is a number outside the port range.
	token, port, ok = addr.Resolve("s-abc-99999.localhost")
	if !ok || token != "abc-99999" || port != "" {
		t.Errorf("got token %q port %q ok %v", token, port, ok)
	}
}

func TestAddressing_NoTokenNoAddress(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "localhost", Scheme: "http"}

	// Nothing is serving, so there is nothing to hand back.
	if got := addr.URL(""); got != "" {
		t.Errorf("URL: got %q", got)
	}
	if got := addr.URLs("", 3000, []int{5173}); got != nil {
		t.Errorf("URLs: got %v", got)
	}
}

func TestAddressing_URLsCoverEveryPort(t *testing.T) {
	t.Parallel()
	addr := Addressing{Domain: "localhost", Scheme: "http"}

	urls := addr.URLs("abc", 3000, []int{5173, 9229})
	if len(urls) != 3 {
		t.Fatalf("want the primary plus both extras, got %v", urls)
	}
	if urls["3000"] != addr.URL("abc") {
		t.Errorf("primary: got %q", urls["3000"])
	}
	for _, port := range []int{5173, 9229} {
		key := strconv.Itoa(port)
		if urls[key] != addr.PortURL("abc", port) {
			t.Errorf("port %d: got %q", port, urls[key])
		}
	}
}

func TestIsToken(t *testing.T) {
	t.Parallel()
	minted, err := mintToken()
	if err != nil {
		t.Fatalf("mintToken: %v", err)
	}

	// What the writer mints, the shared-listener tie-break must accept.
	if !IsToken(minted) {
		t.Errorf("minted token %q not recognised", minted)
	}
	// And what a deployment might reasonably declare, it must not — those hosts
	// belong to the neighbouring data plane.
	for _, s := range []string{"", "foo", "abc-dev", strings.Repeat("a", 31), strings.Repeat("a", 33), strings.ToUpper(minted), strings.Repeat("g", 32)} {
		if IsToken(s) {
			t.Errorf("%q recognised as a token", s)
		}
	}
}

// Preview hosts are their own grammar: neither prefix resolves under the
// other, so a preview listener can never be handed an agent host.
func TestAddressing_PreviewIsASeparateGrammar(t *testing.T) {
	agent := Addressing{Domain: "sandboxes.test"}
	preview := Addressing{Domain: "sandboxes.test", Prefix: PreviewPrefix}

	host := preview.Host("tok3n", 5173)
	if host != "p-tok3n-5173.sandboxes.test" {
		t.Fatalf("preview host: got %q", host)
	}
	if token, port, ok := preview.Resolve(host); !ok || token != "tok3n" || port != "5173" {
		t.Errorf("preview resolve: got %q %q %v", token, port, ok)
	}
	if _, _, ok := agent.Resolve(host); ok {
		t.Error("an agent grammar must not resolve a preview host")
	}
	if _, _, ok := preview.Resolve(agent.Host("tok3n", 0)); ok {
		t.Error("a preview grammar must not resolve an agent host")
	}
	if !preview.Preview() || agent.Preview() {
		t.Error("Preview() must report the grammar")
	}
}

// PortURLs is what preview URLs are rendered with: extra ports only, and
// nothing at all without a domain or a token.
func TestAddressing_PortURLsOmitThePrimary(t *testing.T) {
	preview := Addressing{Domain: "preview.test", Scheme: "https", Prefix: PreviewPrefix}
	urls := preview.PortURLs("tok3n", []int{5173, 9229})
	if len(urls) != 2 || urls["5173"] != "https://p-tok3n-5173.preview.test" {
		t.Errorf("urls: got %v", urls)
	}
	if got := (Addressing{Prefix: PreviewPrefix}).PortURLs("tok3n", []int{5173}); got != nil {
		t.Errorf("no domain: want nil, got %v", got)
	}
	if got := preview.PortURLs("", []int{5173}); got != nil {
		t.Errorf("no token: want nil, got %v", got)
	}
	if got := preview.PortURLs("tok3n", nil); got != nil {
		t.Errorf("no ports: want nil, got %v", got)
	}
}

func TestAddressing_PortURLTemplate(t *testing.T) {
	t.Parallel()
	preview := Addressing{Domain: "fra.appwrite.space", Scheme: "https", Prefix: PreviewPrefix}

	tmpl := preview.PortURLTemplate("abc123")
	if tmpl != "https://p-abc123-{port}.fra.appwrite.space" {
		t.Fatalf("template: got %q", tmpl)
	}
	// Filling the placeholder yields exactly the host Resolve reads back.
	host := strings.TrimPrefix(strings.ReplaceAll(tmpl, PortPlaceholder, "5173"), "https://")
	token, port, ok := preview.Resolve(host)
	if !ok || token != "abc123" || port != "5173" {
		t.Errorf("filled template resolves to (%q, %q, %v)", token, port, ok)
	}
	if got := preview.PortURLTemplate(""); got != "" {
		t.Errorf("no token, no template: got %q", got)
	}
	if got := (Addressing{Prefix: PreviewPrefix}).PortURLTemplate("abc123"); got != "" {
		t.Errorf("no domain, no template: got %q", got)
	}
}
