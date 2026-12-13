package config

import (
	"encoding/base64"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("FIREBASE_PROJECT_ID", "")
	if _, err := Load(); err == nil {
		t.Fatal("missing settings should fail")
	}
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("FIREBASE_PROJECT_ID", "p")
	t.Setenv("PORT", "9000")
	t.Setenv("FIREBASE_SERVICE_ACCOUNT", base64.StdEncoding.EncodeToString([]byte(`{"type":"service_account"}`)))
	t.Setenv("PUSH_INTERVAL", "5s")
	t.Setenv("CORS_ORIGINS", "https://a, https://b")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr() != "0.0.0.0:9000" || string(c.FirebaseServiceAccount) != `{"type":"service_account"}` || c.PushInterval != 5*time.Second || len(c.CORSOrigins) != 2 || !c.PushWorker {
		t.Fatalf("%+v", c)
	}
	t.Setenv("FIREBASE_SERVICE_ACCOUNT", "not base64 !!")
	t.Setenv("PUSH_WORKER", "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("bad values should fail")
	}
}
