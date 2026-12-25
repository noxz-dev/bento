package blob

import (
	"os"
	"path/filepath"
	"testing"

	"bento/internal/config"
)

func TestTheVariableWinsOverTheKeyFile(t *testing.T) {
	const name = "BENTO_TEST_S3_KEY"
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{"from-variable\n": "from-variable", "": "from-file"} {
		t.Setenv(name, value)
		if got, err := secretKey(config.Blob{AccessKey: "a", SecretKeyFile: file, SecretKeyEnv: name}); err != nil || got != want {
			t.Errorf("with the variable %q: %q, %v", value, got, err)
		}
	}
}
