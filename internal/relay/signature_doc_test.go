package relay

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Le vecteur et le code PHP de docs/API.md doivent donner la même signature que le relais.
func TestDocumentedSignature(t *testing.T) {
	doc, err := os.ReadFile("../../docs/API.md")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"verb":"GET","path":"setting/get"}`
	want := Signature("secret-de-test", "1767225600", "nonce-0123456789abcdef", "POST", "/v1/cj/call", []byte(body))
	if !strings.Contains(string(doc), want) {
		t.Fatalf("docs/API.md doit donner la signature %s", want)
	}
	m := regexp.MustCompile("(?s)<!-- exemple-php.*?```php\n(.*?)```").FindSubmatch(doc)
	if m == nil {
		t.Fatal("exemple PHP absent")
	}
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("php n'est pas installé")
	}
	out, err := exec.Command(php, "-r", string(m[1])+`echo sh_sign('secret-de-test','1767225600','nonce-0123456789abcdef','POST','/v1/cj/call','`+body+`');`).CombinedOutput()
	if err != nil || string(out) != want {
		t.Fatalf("PHP donne %q (%v), le relais %q", out, err, want)
	}
}
