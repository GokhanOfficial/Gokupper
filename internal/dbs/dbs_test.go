package dbs

import (
	"testing"

	"gokupper/internal/dockerx"
)

func TestDetectUsesMultipleEvidence(t *testing.T) {
	cases := []struct {
		name string
		c    dockerx.Container
		want string
	}{
		{"postgres", dockerx.Container{Image: "postgres:16", Env: map[string]string{"POSTGRES_PASSWORD": "x"}}, Postgres},
		{"postgres custom image name", dockerx.Container{Image: "acme/mydb:1", Env: map[string]string{"POSTGRES_USER": "u"},
			Mounts: []dockerx.Mount{{Type: "volume", Destination: "/var/lib/postgresql/data"}}}, Postgres},
		{"mongo", dockerx.Container{Image: "mongo:8", Env: map[string]string{"MONGO_INITDB_ROOT_USERNAME": "r"}}, Mongo},
		{"mariadb", dockerx.Container{Image: "mariadb:11", Env: map[string]string{"MARIADB_ROOT_PASSWORD": "r"}}, MariaDB},
		{"valkey", dockerx.Container{Image: "valkey/valkey:8", Cmd: []string{"valkey-server"}}, Valkey},
		// name-only guesses must NOT trigger
		{"mongo-express is a web UI", dockerx.Container{Image: "mongo-express:1", ExposedPorts: []string{"8081/tcp"}}, ""},
		{"app with postgres env only", dockerx.Container{Image: "myapp:1", Env: map[string]string{"POSTGRES_USER": "u", "POSTGRES_PASSWORD": "p"}}, ""},
		{"container named postgres", dockerx.Container{Name: "postgres-proxy", Image: "nginx:1"}, ""},
	}
	for _, c := range cases {
		got, _, ok := Detect(&c.c)
		if (c.want == "") == ok || got != c.want {
			t.Errorf("%s: got %q ok=%v, want %q", c.name, got, ok, c.want)
		}
	}
}

func TestAppDependencies(t *testing.T) {
	deps := AppDependencies(map[string]string{
		"DATABASE_URL": "postgres://u:p@app-db:5432/x",
		"MONGODB_URI":  "mongodb://u:p@app-mongo:27017/APP",
		"DB_HOST":      "external.example.com",
		"OTHER":        "x",
	})
	m := map[string]string{}
	for _, d := range deps {
		m[d.Host] = d.Kind
	}
	if _, ok := m["external.example.com"]; !ok {
		t.Fatal("DB_HOST not recorded")
	}
	if m["app-db"] != Postgres || m["app-mongo"] != Mongo {
		t.Fatalf("deps: %v", m)
	}
}

func TestCheckPGVersion(t *testing.T) {
	if CheckPGVersion("16", "15") == nil {
		t.Fatal("downgrade must be refused")
	}
	if CheckPGVersion("16", "17") != nil || CheckPGVersion("16", "16") != nil {
		t.Fatal("same/newer major must be allowed")
	}
}

func TestMongoURIEscapesAndStaysOutOfArgs(t *testing.T) {
	in := &Instance{Creds: Creds{User: "ro@ot", Password: "p:w/d", AuthDB: "admin"}}
	u := mongoURI(in, "27017")
	if u != "mongodb://ro%40ot:p%3Aw%2Fd@localhost:27017/?authSource=admin&directConnection=true" {
		t.Fatal(u)
	}
}
