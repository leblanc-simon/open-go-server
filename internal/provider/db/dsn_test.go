package db

import (
	"net/url"
	"strings"
	"testing"
)

func TestDSNEncodesPassword(t *testing.T) {
	// Notre alphabet de mots de passe contient « + » et « = », qui ont une
	// signification dans une URL : ils doivent être encodés, sinon la chaîne de
	// connexion est fausse et l'erreur est difficile à diagnostiquer.
	dsn, err := DSN(Endpoint{Engine: "mysql", Version: "8.0"}, "shopfr", "shopfr", "a+b=c/d@e")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("DSN non analysable : %v\n%s", err, dsn)
	}
	pass, _ := u.User.Password()
	if pass != "a+b=c/d@e" {
		t.Errorf("mot de passe restitué %q", pass)
	}
	if u.Scheme != "mysql" || u.Host != "127.0.0.1:3306" || u.Path != "/shopfr" {
		t.Errorf("DSN inattendu : %s", dsn)
	}
	if !strings.Contains(dsn, "serverVersion=8.0") || !strings.Contains(dsn, "charset=utf8mb4") {
		t.Errorf("paramètres manquants : %s", dsn)
	}
}

func TestDSNPostgres(t *testing.T) {
	dsn, err := DSN(Endpoint{Engine: "postgres", Port: 5433, Version: "16"}, "shopfr", "shopfr", "x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dsn, "postgresql://shopfr:x@127.0.0.1:5433/shopfr") {
		t.Errorf("DSN PostgreSQL : %s", dsn)
	}
}

func TestDSNUnknownEngine(t *testing.T) {
	if _, err := DSN(Endpoint{Engine: "oracle"}, "a", "b", "c"); err == nil {
		t.Error("moteur inconnu accepté")
	}
}

func TestAMQPDSNHasNoEncodedSlash(t *testing.T) {
	dsn := AMQPDSN("", 0, "shopfr", "x", "shopfr")
	if strings.Contains(dsn, "%2F") {
		t.Errorf("le vhost sans barre oblique évite tout encodage : %s", dsn)
	}
	if dsn != "amqp://shopfr:x@127.0.0.1:5672/shopfr" {
		t.Errorf("DSN AMQP : %s", dsn)
	}
}

func TestEnvVarName(t *testing.T) {
	cases := map[string]string{
		"":          "DATABASE_URL",
		"analytics": "ANALYTICS_DATABASE_URL",
		"read-only": "READ_ONLY_DATABASE_URL",
	}
	for role, want := range cases {
		if got := EnvVarName(role); got != want {
			t.Errorf("EnvVarName(%q) = %q, attendu %q", role, got, want)
		}
	}
}

// TestServerVersionMySQLAuCorrectif verrouille D144 : MySQL garde le correctif,
// sans le suffixe de la distribution ; MariaDB se nomme, faute de quoi Doctrine
// le prend pour un MySQL.
func TestServerVersionMySQLAuCorrectif(t *testing.T) {
	cas := []struct{ brute, moteur, version string }{
		{"8.0.36", "mysql", "8.0.36"},
		{"8.0.36-0ubuntu0.22.04.1", "mysql", "8.0.36"},
		{"8.4.3-log", "mysql", "8.4.3"},
		{"5.7.44-48-log", "mysql", "5.7.44"},
		{"9.1", "mysql", "9.1"},
		{"10.11.6-MariaDB-0+deb12u1", "mariadb", "mariadb-10.11.6"},
		{"11.4.2-MariaDB", "mariadb", "mariadb-11.4.2"},
		{"5.5.5-10.6.18-MariaDB-log", "mariadb", "mariadb-10.6.18"},
	}
	for _, c := range cas {
		moteur, version := serverVersion(c.brute)
		if moteur != c.moteur || version != c.version {
			t.Errorf("serverVersion(%q) = %s %s, attendu %s %s", c.brute, moteur, version, c.moteur, c.version)
		}
	}
	dsn, err := DSN(Endpoint{Engine: "mysql", Version: "8.0.36"}, "shopfr", "shopfr", "x")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("serverVersion"); got != "8.0.36" {
		t.Errorf("serverVersion au correctif absent : %s", dsn)
	}
}

func TestDSNMariaDBNommeLeMoteur(t *testing.T) {
	dsn, err := DSN(Endpoint{Engine: "mariadb", Version: "mariadb-10.11.6"}, "shopfr", "shopfr", "x")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "mysql" || u.Query().Get("serverVersion") != "mariadb-10.11.6" {
		t.Errorf("DSN MariaDB : %s", dsn)
	}
}
