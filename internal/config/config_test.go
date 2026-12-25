package config

import "testing"

func TestLoad(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("FIREBASE_PROJECT_ID", "")
	if _, err := Load(); err == nil {
		t.Fatal("missing settings should fail")
	}
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("FIREBASE_PROJECT_ID", "p")
	t.Setenv("PORT", "9000")
	t.Setenv("CORS_ORIGINS", "https://a, https://b")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr() != "0.0.0.0:9000" || len(c.CORSOrigins) != 2 || c.TombstoneDays != 180 {
		t.Fatalf("%+v", c)
	}
	t.Setenv("TOMBSTONE_DAYS", "soon")
	if _, err := Load(); err == nil {
		t.Fatal("bad values should fail")
	}
}
