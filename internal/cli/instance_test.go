package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// multiInstances crée le projet multi-instances des tests (D143) : deux
// instances, une base, Messenger, un worker et une tâche par instance.
func (h *harness) multiInstances(t *testing.T) {
	t.Helper()
	h.mustRun("init")
	h.mustRunPartial("site", "create", "app.example", "--kind", "php-symfony", "--id", "juris",
		"--db", "mysql", "--messenger", "async", "--service", "symfony-messenger:async:1",
		"--cron", "0 3 * * *:bin/console app:purge", "--tls=false",
		"--instance", "un=un.example,www.un.example", "--instance", "deux=deux.example", "--yes")
}

// globUn rend l'unique fichier que désigne un motif sous le préfixe.
func (h *harness) globUn(t *testing.T, motif string) string {
	t.Helper()
	found, err := filepath.Glob(h.path(motif))
	if err != nil || len(found) != 1 {
		t.Fatalf("%s : %v (%v)", motif, found, err)
	}
	data, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSiteCreateAvecInstances(t *testing.T) {
	h := newHarness(t)
	h.multiInstances(t)

	decl := h.read(t, "etc/ogs/projects/juris.yaml")
	for _, want := range []string{"instances:", "name: un", "name: deux", "instance: un", "juris_un", "juris_deux"} {
		if !strings.Contains(decl, want) {
			t.Errorf("déclaration sans %q :\n%s", want, decl)
		}
	}
	// Un fichier de variables par instance, en 0600, inclus par son pool.
	for _, inst := range []string{"un", "deux"} {
		for _, f := range []string{"juris." + inst + ".env", "juris." + inst + ".fpm.conf"} {
			info, err := os.Stat(h.path("etc", "ogs", "env", f))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("%s en %o", f, info.Mode().Perm())
			}
		}
		pool := h.globUn(t, "etc/php/*/fpm/pool.d/juris_"+inst+".conf")
		if !strings.Contains(pool, "include = "+h.path("etc", "ogs", "env", "juris."+inst+".fpm.conf")) {
			t.Errorf("le pool de %s n'inclut pas ses variables :\n%s", inst, pool)
		}
		if !strings.Contains(h.read(t, "etc/ogs/env/juris."+inst+".env"), "OGS_INSTANCE="+inst) {
			t.Errorf("OGS_INSTANCE absente pour %s", inst)
		}
		cron := h.globUn(t, "etc/systemd/system/ogs-juris-cron-*-"+inst+".service")
		if !strings.Contains(cron, "EnvironmentFile="+h.path("etc", "ogs", "env", "juris."+inst+".env")) {
			t.Errorf("la tâche de %s ne lit pas ses variables :\n%s", inst, cron)
		}
		unit := h.globUn(t, "etc/systemd/system/ogs-juris-*-"+inst+"@.service")
		if !strings.Contains(unit, "EnvironmentFile="+h.path("etc", "ogs", "env", "juris."+inst+".env")) {
			t.Errorf("le service de %s ne lit pas ses variables :\n%s", inst, unit)
		}
	}
	// Aucune valeur de variable dans un fichier lisible de tous.
	if vh := h.globUn(t, "etc/apache2/sites-available/juris_un.conf"); !strings.Contains(vh, "un.example") ||
		strings.Contains(vh, "deux.example") || strings.Contains(vh, "DATABASE_URL") {
		t.Errorf("vhost de l'instance un :\n%s", vh)
	}

	// Un second plan n'a rien à faire des instances.
	out := h.mustRunPartial("plan", "juris")
	if strings.Contains(out, "variables de l'instance") && !strings.Contains(out, "secrets relus") {
		t.Errorf("les variables d'instance doivent être conformes au second plan :\n%s", out)
	}

	out = h.mustRun("instance", "list", "juris")
	if !strings.Contains(out, "un.example") || !strings.Contains(out, "deux.example") {
		t.Errorf("instance list :\n%s", out)
	}
}

func TestInstanceAddPuisRemove(t *testing.T) {
	h := newHarness(t)
	h.multiInstances(t)
	h.mustRun("instance", "add", "juris", "trois", "trois.example", "--env", "TENANT=trois")
	h.mustRunPartial("apply", "juris", "--yes")
	if !strings.Contains(h.read(t, "etc/ogs/env/juris.trois.env"), "TENANT=trois") {
		t.Error("la variable déclarée de l'instance ajoutée manque")
	}
	h.globUn(t, "etc/php/*/fpm/pool.d/juris_trois.conf")

	// Une instance au domaine déjà servi est refusée.
	if out, code := h.run("instance", "add", "juris", "quatre", "un.example"); code == CodeOK {
		t.Errorf("domaine d'une autre instance accepté :\n%s", out)
	}

	out := h.mustRun("instance", "remove", "juris", "trois")
	if !strings.Contains(out, "base") {
		t.Errorf("le retrait doit dire que la base reste :\n%s", out)
	}
	h.mustRunPartial("apply", "juris", "--yes")
	for _, motif := range []string{"etc/ogs/env/juris.trois.*", "etc/php/*/fpm/pool.d/juris_trois.conf",
		"etc/systemd/system/ogs-juris-*-trois*"} {
		if found, _ := filepath.Glob(h.path(motif)); len(found) > 0 {
			t.Errorf("restes de l'instance retirée : %v", found)
		}
	}
	// La dernière instance ne se retire pas.
	h.mustRun("instance", "remove", "juris", "deux")
	if _, code := h.run("instance", "remove", "juris", "un"); code == CodeOK {
		t.Error("le retrait de la dernière instance doit être refusé")
	}
}

func TestSecretsEnvExigeLInstance(t *testing.T) {
	h := newHarness(t)
	h.multiInstances(t)
	if _, code := h.run("secrets", "env", "juris"); code != CodeUsage {
		t.Errorf("secrets env sans --instance : code %d, attendu %d", code, CodeUsage)
	}
	out, _ := h.run("secrets", "env", "juris", "--instance", "deux")
	if !strings.Contains(out, "juris_deux") {
		t.Errorf("secrets env --instance deux :\n%s", out)
	}
}

func TestSiteCloneRefuseUnProjetMultiInstances(t *testing.T) {
	h := newHarness(t)
	h.multiInstances(t)
	out, code := h.run("site", "clone", "juris", "--to", "prep", "--yes")
	if code != CodeUsage || !strings.Contains(out, "instance") {
		t.Errorf("clone d'un projet multi-instances : code %d\n%s", code, out)
	}
}

// Un vhost et un compte AMQP par instance, posés par l'apply, retirés par
// « instance remove » puis par « project delete » (D143).
func TestInstancesUnVhostAMQPParInstance(t *testing.T) {
	h := newHarness(t)
	state := newBrokerState()
	h.mustRun("init")
	h.fakeBroker(t, state)
	h.mustRunPartial("site", "create", "app.example", "--kind", "php-symfony", "--id", "juris",
		"--messenger", "async", "--tls=false",
		"--instance", "un=un.example", "--instance", "deux=deux.example", "--instance", "trois=trois.example", "--yes")
	for _, v := range []string{"juris_un", "juris_deux", "juris_trois"} {
		if !state.vhosts[v] || !state.users[v] {
			t.Errorf("vhost ou compte %s absent du broker : %v %v", v, state.vhosts, state.users)
		}
	}
	if state.vhosts["juris"] {
		t.Error("aucun vhost commun ne doit être posé")
	}
	if env := h.read(t, "etc/ogs/env/juris.deux.env"); !strings.Contains(env, "MESSENGER_TRANSPORT_DSN=") ||
		!strings.Contains(env, "juris_deux") {
		t.Errorf("le DSN de l'instance deux doit viser son vhost :\n%s", env)
	}

	h.mustRun("instance", "remove", "juris", "trois")
	state.writes = nil
	h.mustRunPartial("apply", "juris", "--yes")
	h.mustRunPartial("apply", "juris", "--yes")
	if state.vhosts["juris_trois"] || state.users["juris_trois"] {
		t.Errorf("le vhost de l'instance retirée doit quitter le broker : %v", state.writes)
	}
	if !state.vhosts["juris_un"] {
		t.Error("le vhost d'une instance restante est parti")
	}

	h.mustRunPartial("project", "delete", "juris", "--no-dump", "--yes")
	for _, v := range []string{"juris_un", "juris_deux"} {
		if state.vhosts[v] || state.users[v] {
			t.Errorf("%s resté sur le broker après la suppression", v)
		}
	}
}
