package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/spec"
)

// fauxSDKMAN remplace l'API de SDKMAN le temps du test.
func fauxSDKMAN(t *testing.T, liste string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(liste))
	}))
	précédente := sdkmanAPI
	sdkmanAPI = srv.URL
	t.Cleanup(func() { sdkmanAPI = précédente; srv.Close() })
}

func (h *harness) runtimeDéclaré(t *testing.T, id string) string {
	t.Helper()
	p, err := spec.Load(h.path("etc", "ogs", "projects", id+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return p.Spec.App.Runtime
}

// D139 : un alias Java est résolu une fois, par la commande qui écrit la
// déclaration ; celle-ci ne porte que l'identifiant exact.
func TestLAliasJavaEstRésoluÀLaCréation(t *testing.T) {
	fauxSDKMAN(t, "21.0.9+10-tem,21.0.13.1+2-tem,25.0.5.1+2-tem,21.0.13.1+2-zulu")
	h := newHarness(t)
	h.mustRun("init")

	out := h.mustRun("project", "create", "api.fr", "--kind", "java", "--runtime", "21")
	if !strings.Contains(out, "java 21 → 21.0.13.1+2-tem") {
		t.Errorf("la résolution doit être annoncée :\n%s", out)
	}
	if got := h.runtimeDéclaré(t, "apifr"); got != "21.0.13.1+2-tem" {
		t.Errorf("déclaration : runtime %q, attendu l'identifiant exact", got)
	}

	h.mustRunPartial("site", "create", "jvm.fr", "--kind", "java", "--runtime", "21-zulu", "--tls=false", "--yes")
	if got := h.runtimeDéclaré(t, "jvmfr"); got != "21.0.13.1+2-zulu" {
		t.Errorf("site create : runtime %q, attendu 21.0.13.1+2-zulu", got)
	}

	// La montée de version passe par « runtime install », qui résout de même.
	h.mustRun("runtime", "install", "apifr", "25")
	if got := h.runtimeDéclaré(t, "apifr"); got != "25.0.5.1+2-tem" {
		t.Errorf("runtime install : runtime %q, attendu 25.0.5.1+2-tem", got)
	}
}

// Un alias écrit à la main n'est jamais résolu au plan : il est refusé au plan
// du projet visé, en nommant la commande qui le résout.
func TestUnAliasDansLaDéclarationEstRefuséAuPlan(t *testing.T) {
	fauxSDKMAN(t, "21.0.13.1+2-tem")
	h := newHarness(t)
	h.mustRun("init")
	h.mustRun("project", "create", "api.fr", "--kind", "java", "--runtime", "21.0.13.1+2-tem")
	h.modifierDéclaration(t, "apifr", func(p *model.Project) { p.Spec.App.Runtime = "21-tem" })

	out, code := h.run("plan", "apifr")
	if code != CodeValidation || !strings.Contains(out, "ogs runtime install apifr 21-tem") {
		t.Errorf("plan : code %d, attendu %d et le remède :\n%s", code, CodeValidation, out)
	}
}

func TestUnAliasRefuséNÉcritRien(t *testing.T) {
	h := newHarness(t)
	h.mustRun("init")

	fauxSDKMAN(t, "21.0.0.0-graal,21.0.13.1+2-tem")
	out, code := h.run("project", "create", "api.fr", "--kind", "java", "--runtime", "21-graal")
	if code != CodeValidation || !strings.Contains(out, "GraalVM") {
		t.Errorf("graal : code %d, attendu %d :\n%s", code, CodeValidation, out)
	}
	out, code = h.run("project", "create", "api.fr", "--kind", "java", "--runtime", "21-ms")
	if code != CodeValidation || !strings.Contains(out, "distributions : tem") {
		t.Errorf("distribution absente : code %d, attendu %d :\n%s", code, CodeValidation, out)
	}

	// API injoignable : dépendance absente, et le remède.
	sdkmanAPI = "http://127.0.0.1:1"
	out, code = h.run("project", "create", "api.fr", "--kind", "java", "--runtime", "21")
	if code != CodeDependency || !strings.Contains(out, "identifiant complet") {
		t.Errorf("API injoignable : code %d, attendu %d :\n%s", code, CodeDependency, out)
	}

	// Un autre runtime ne passe jamais par SDKMAN : « 22 » reste « 22 ».
	h.mustRun("project", "create", "node.fr", "--kind", "node", "--runtime", "22")
	if got := h.runtimeDéclaré(t, "nodefr"); got != "22" {
		t.Errorf("node : runtime %q, attendu 22 tel quel", got)
	}
	if _, err := spec.Load(h.path("etc", "ogs", "projects", "apifr.yaml")); err == nil {
		t.Error("aucune déclaration ne doit rester d'une création refusée")
	}
}
