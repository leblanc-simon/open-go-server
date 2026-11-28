package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Extrait de la liste publiée par SDKMAN (linuxx64, novembre 2026) : variantes
// -fx et -crac, préversion, numérotations de la famille GraalVM.
var publiées = strings.Split("8.0.512.0+8.1-amzn,8.514.1.1-amzn,17.0.21.1.2-amzn,21.0.13.1.2-amzn,"+
	"17.0.12-graal,21.0.0.0-graal,25.0.5.1-graal,25.6.5.1-graal,21.0.2-graalce,25.6.5.1-graalce,"+
	"23.1.0.0-mandrel,25.0.4.1-mandrel,25.r25-mandrel,23.1.13.1+1-nik,"+
	"17.0.21.0-fx+3.1-zulu,17.0.21.1.1-crac+1-zulu,17.0.21.1+2-zulu,21.0.13.1+2-zulu,"+
	"27.0.1.1-open,28.0.0.0+ea.25-open,"+
	"17.0.21.1+2-tem,21.0.5+11-tem,21.0.13.1+2-tem,21.0.9+10-tem,25.0.5.1+2-tem,8.0.514.0+1-tem", ",")

// D139 : un alias désigne la dernière version publiée de sa majeure et de sa
// distribution, Temurin à défaut ; variantes et préversions n'en sont jamais.
func TestUnAliasJavaDésigneLaDernièreVersionDeSaMajeure(t *testing.T) {
	for _, c := range []struct{ alias, attendu string }{
		{"21", "21.0.13.1+2-tem"},
		{"21-tem", "21.0.13.1+2-tem"},
		{"8", "8.0.514.0+1-tem"},
		{"8-amzn", "8.514.1.1-amzn"},
		{"17-zulu", "17.0.21.1+2-zulu"},
		{"27-open", "27.0.1.1-open"},
	} {
		a, ok, err := ParseJavaAlias(c.alias)
		if !ok || err != nil {
			t.Fatalf("%s : alias attendu, obtenu ok=%v err=%v", c.alias, ok, err)
		}
		got, err := a.Pick(publiées)
		if err != nil || got != c.attendu {
			t.Errorf("%s → %q (%v), attendu %q", c.alias, got, err, c.attendu)
		}
	}
}

func TestLeBuildDépartageDeuxVersionsÉgales(t *testing.T) {
	a := JavaAlias{Major: 21, Distribution: "tem"}
	got, err := a.Pick([]string{"21.0.5+9-tem", "21.0.5+11-tem", "21.0.5-tem"})
	if err != nil || got != "21.0.5+11-tem" {
		t.Errorf("obtenu %q (%v), attendu 21.0.5+11-tem", got, err)
	}
}

func TestUnIdentifiantCompletNEstPasUnAlias(t *testing.T) {
	for _, v := range []string{"21.0.13.1+2-tem", "8.514.1.1-amzn", "25.r25-mandrel", "lts"} {
		if _, ok, err := ParseJavaAlias(v); ok || err != nil {
			t.Errorf("%s : ok=%v err=%v, attendu ni alias ni erreur", v, ok, err)
		}
	}
}

// La famille GraalVM est numérotée d'après GraalVM : l'alias y est refusé.
func TestLAliasEstRefuséPourLaFamilleGraalVM(t *testing.T) {
	for _, v := range []string{"21-graal", "25-graalce", "21-mandrel", "23-nik"} {
		_, ok, err := ParseJavaAlias(v)
		if !ok || !errors.Is(err, ErrJavaAlias) || !strings.Contains(err.Error(), "GraalVM") {
			t.Errorf("%s : ok=%v err=%v, attendu un refus qui nomme GraalVM", v, ok, err)
		}
	}
}

func TestUnAliasSansVersionPubliéeNommeLesDistributions(t *testing.T) {
	_, err := JavaAlias{Major: 21, Distribution: "ms"}.Pick(publiées)
	if !errors.Is(err, ErrJavaAlias) || !strings.Contains(err.Error(), "amzn, tem, zulu") {
		t.Errorf("attendu les distributions de Java 21 hors GraalVM, obtenu %v", err)
	}
	// La préversion n'est pas retenue : Java 28 n'est pas publiée.
	if _, err := (JavaAlias{Major: 28, Distribution: "open"}).Pick(publiées); !errors.Is(err, ErrJavaAlias) {
		t.Errorf("Java 28 en préversion seulement : refus attendu, obtenu %v", err)
	}
}

func TestLaListeDeSDKMANEstLueEtFiltrée(t *testing.T) {
	var chemin string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chemin = r.URL.Path
		_, _ = w.Write([]byte("21.0.13.1+2-tem, 17.0.21.1+2-tem,../x,\n"))
	}))
	defer srv.Close()
	ids, err := SDKMANJavaVersions(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(chemin, "/candidates/java/linux") || !strings.HasSuffix(chemin, "/versions/all") {
		t.Errorf("chemin demandé : %s", chemin)
	}
	if strings.Join(ids, ",") != "21.0.13.1+2-tem,17.0.21.1+2-tem" {
		t.Errorf("identifiants lus : %q", ids)
	}
}

func TestUneListeIllisibleOuRefuséeEstUneErreur(t *testing.T) {
	for _, c := range []struct {
		code int
		body string
	}{{http.StatusInternalServerError, "21.0.13.1+2-tem"}, {http.StatusOK, ""}, {http.StatusOK, "<html>"}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			_, _ = w.Write([]byte(c.body))
		}))
		if _, err := SDKMANJavaVersions(context.Background(), srv.URL); err == nil {
			t.Errorf("réponse %d %q : erreur attendue", c.code, c.body)
		}
		srv.Close()
	}
}
