package cron

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/exec"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
)

// D140 : chaque tâche devient une paire d'unités systemd.

func planTimers(t *testing.T, prov *Provider, proj *model.Project) []*engine.Step {
	t.Helper()
	obs, err := prov.ObserveTimers(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := prov.PlanTimers(context.Background(), proj, obs)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func appliqueTimers(t *testing.T, prov *Provider, proj *model.Project) {
	t.Helper()
	plan := &engine.Plan{Project: proj.ID()}
	for _, s := range planTimers(t, prov, proj) {
		plan.Add(s)
	}
	if _, err := engine.Execute(context.Background(), plan, engine.Options{}); err != nil {
		t.Fatal(err)
	}
}

func etapeTimer(steps []*engine.Step, resource string) *engine.Step {
	for _, s := range steps {
		if s.Resource == resource {
			return s
		}
	}
	return nil
}

func lireUnite(t *testing.T, prov *Provider, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(prov.Paths.SystemdDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// systemdTimers tient lieu de systemctl : il rend les unités qu'on lui donne et
// note chaque appel.
type systemdTimers struct {
	unites string
	appels [][]string
}

func (s *systemdTimers) Simulated() bool { return false }

func (s *systemdTimers) Run(_ context.Context, c exec.Command) (exec.Result, error) {
	s.appels = append(s.appels, append([]string{c.Name}, c.Args...))
	if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "list-units" {
		return exec.Result{Stdout: s.unites}, nil
	}
	return exec.Result{}, nil
}

func (s *systemdTimers) a(args ...string) bool {
	want := append([]string{"systemctl"}, args...)
	for _, a := range s.appels {
		if slices.Equal(a, want) {
			return true
		}
	}
	return false
}

func sousSystemd(t *testing.T) {
	t.Helper()
	old := systemdBooted
	systemdBooted = func() bool { return true }
	t.Cleanup(func() { systemdBooted = old })
}

func TestUneTacheDevientUnServiceEtUnTimer(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{
		Name: "scheduler", Schedule: "*/5 * * * *", Command: "bin/console app:run --at=\"$(date +%F)\"",
	}}
	appliqueTimers(t, prov, proj)

	service := lireUnite(t, prov, "ogs-shopfr-cron-scheduler.service")
	log := filepath.Join(proj.Spec.Layout.LogDir, "cron-scheduler.log")
	for _, attendu := range []string{
		"Type=oneshot",
		"User=shopfr",
		"Environment=TZ=Europe/Paris",
		"Environment=SHELL=/bin/sh",
		"StandardOutput=append:" + log,
		"TimeoutStartSec=infinity",
		// La commande est citée pour systemd : « $ » et « % » doublés.
		`$$(date +%%F)`,
		"/usr/bin/flock -n",
	} {
		if !strings.Contains(service, attendu) {
			t.Errorf("service : %q absent :\n%s", attendu, service)
		}
	}
	if !strings.Contains(service, "ExecStart=/bin/sh -c \"cd '") {
		t.Errorf("ExecStart :\n%s", service)
	}
	if strings.Contains(service, "[Install]") || strings.Contains(service, "\nPartOf=") {
		t.Errorf("le service n'appartient qu'à son timer :\n%s", service)
	}
	timer := lireUnite(t, prov, "ogs-shopfr-cron-scheduler.timer")
	for _, attendu := range []string{
		"OnCalendar=*-*-* *:0/5:00 Europe/Paris", "AccuracySec=1s", "WantedBy=timers.target",
	} {
		if !strings.Contains(timer, attendu) {
			t.Errorf("timer : %q absent :\n%s", attendu, timer)
		}
	}
	for name, resource := range map[string]string{
		"ogs-shopfr-cron-scheduler.service": "cron/service/scheduler",
		"ogs-shopfr-cron-scheduler.timer":   "cron/timer/scheduler",
	} {
		owner, got, err := fs.ManagedResource(filepath.Join(prov.Paths.SystemdDir(), name))
		if err != nil || owner != "shopfr" || got != resource {
			t.Errorf("%s : en-tête %s %s (%v)", name, owner, got, err)
		}
	}
	// Le journal est pré-créé, et le timer activé comme le ferait « enable ».
	if _, err := os.Stat(log); err != nil {
		t.Errorf("journal : %v", err)
	}
	link := filepath.Join(prov.Paths.SystemdDir(), "timers.target.wants", "ogs-shopfr-cron-scheduler.timer")
	if target, err := os.Readlink(link); err != nil || target != filepath.Join(prov.Paths.SystemdDir(), "ogs-shopfr-cron-scheduler.timer") {
		t.Errorf("lien d'activation : %q (%v)", target, err)
	}

	// Rien ne bouge au second passage.
	for _, s := range planTimers(t, prov, proj) {
		if s.Mutates() {
			t.Errorf("second plan : %s %s", s.Resource, s.Summary)
		}
	}
}

// cron fait un OU du jour du mois et du jour de semaine, systemd un ET : deux
// lignes dans le même timer.
func TestJourDuMoisEtJourDeSemaineDonnentDeuxEcheances(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "rapport", Schedule: "0 6 1 * 1", Command: "/bin/true",
		Timezone: "UTC"}}
	appliqueTimers(t, prov, proj)
	timer := lireUnite(t, prov, "ogs-shopfr-cron-rapport.timer")
	if !strings.Contains(timer, "OnCalendar=*-*-1 6:0:00 UTC\nOnCalendar=Mon *-*-* 6:0:00 UTC\n") {
		t.Errorf("deux échéances attendues :\n%s", timer)
	}
	if !strings.Contains(lireUnite(t, prov, "ogs-shopfr-cron-rapport.service"), "Environment=TZ=UTC") {
		t.Error("le fuseau de la tâche l'emporte sur celui du parc")
	}
}

func TestLePlanRefuseCeQueLesTimersNePeuventPorter(t *testing.T) {
	cas := []struct {
		nom      string
		decl     model.CronJob
		fallback string
		motif    string
	}{
		{"heure 2", model.CronJob{Name: "purge", Schedule: "30 2 * * *"}, "", "02:00 et 03:00"},
		{"plage", model.CronJob{Name: "purge", Schedule: "0 1-3 * * *"}, "", "02:00 et 03:00"},
		{"fuseau", model.CronJob{Name: "a", Schedule: "0 4 * * *", Timezone: "Europe/Atlantide"}, "", "Atlantide"},
		{"fuseau du parc", model.CronJob{Name: "a", Schedule: "0 4 * * *"}, "Mars/Olympus", "cron.timezone"},
	}
	for _, c := range cas {
		prov, proj := fixture(t)
		prov.Timezone = c.fallback
		c.decl.Command = "/bin/true"
		proj.Spec.Crons = []model.CronJob{c.decl}
		_, err := prov.PlanTimers(context.Background(), proj, TimerObserved{})
		if err == nil || !strings.Contains(err.Error(), c.motif) {
			t.Errorf("%s : %v", c.nom, err)
		}
	}
	// L'heure 2 reste admise en UTC, « * » et « */n » partout.
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{
		{Name: "a", Schedule: "30 2 * * *", Command: "/bin/true", Timezone: "UTC"},
		{Name: "b", Schedule: "0 */2 * * *", Command: "/bin/true"},
	}
	if _, err := prov.PlanTimers(context.Background(), proj, TimerObserved{}); err != nil {
		t.Error(err)
	}
}

func TestUneTacheDesactiveeGardeSesUnitesSansTimerActif(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true"}}
	appliqueTimers(t, prov, proj)
	link := filepath.Join(prov.Paths.SystemdDir(), "timers.target.wants", "ogs-shopfr-cron-purge.timer")
	if _, err := os.Lstat(link); err != nil {
		t.Fatal(err)
	}
	off := false
	proj.Spec.Crons[0].Enabled = &off
	s := etapeTimer(planTimers(t, prov, proj), "cron/activation/purge")
	if s == nil || s.Action != engine.Delete {
		t.Fatalf("désactivation attendue : %+v", s)
	}
	appliqueTimers(t, prov, proj)
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("lien resté : %v", err)
	}
	// Les unités restent : « ogs cron run » exécute la tâche par la même commande.
	lireUnite(t, prov, "ogs-shopfr-cron-purge.service")
	lireUnite(t, prov, "ogs-shopfr-cron-purge.timer")
}

func TestUneTacheRetireePerdSesUnites(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{
		{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true"},
		{Name: "stats", Schedule: "0 5 * * *", Command: "/bin/true"},
	}
	appliqueTimers(t, prov, proj)
	// Un fichier homonyme qu'ogs n'a pas écrit n'est jamais retiré (D76).
	etranger := filepath.Join(prov.Paths.SystemdDir(), "ogs-shopfr-cron-autre.timer")
	if err := os.WriteFile(etranger, []byte("[Timer]\nOnCalendar=daily\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sd := &systemdTimers{unites: "ogs-shopfr-cron-purge.timer loaded active waiting x\n" +
		"ogs-shopfr-cron-stats.timer loaded active waiting x\n"}
	prov.Exec = sd
	sousSystemd(t)
	proj.Spec.Crons = proj.Spec.Crons[:1]
	steps := planTimers(t, prov, proj)
	arret := etapeTimer(steps, "cron/activation/stats")
	if arret == nil || arret.Action != engine.Delete {
		t.Fatalf("arrêt du timer retiré attendu : %+v", arret)
	}
	appliqueTimers(t, prov, proj)
	if !sd.a("stop", "ogs-shopfr-cron-stats.timer") {
		t.Errorf("timer non arrêté : %v", sd.appels)
	}
	// Le service n'est jamais arrêté : une exécution en cours va à son terme.
	if sd.a("stop", "ogs-shopfr-cron-stats.service") {
		t.Error("le service d'une tâche retirée ne doit pas être interrompu")
	}
	for _, name := range []string{"ogs-shopfr-cron-stats.service", "ogs-shopfr-cron-stats.timer",
		"timers.target.wants/ogs-shopfr-cron-stats.timer"} {
		if _, err := os.Lstat(filepath.Join(prov.Paths.SystemdDir(), name)); !os.IsNotExist(err) {
			t.Errorf("%s resté : %v", name, err)
		}
	}
	if _, err := os.Stat(etranger); err != nil {
		t.Errorf("fichier étranger retiré : %v", err)
	}
	lireUnite(t, prov, "ogs-shopfr-cron-purge.timer")
}

// Les cinq états valent pour les unités de tâche comme pour toute unité : une
// retouche ne part que sous --force, sauvegardée.
func TestUnTimerRetoucheExigeForce(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true"}}
	appliqueTimers(t, prov, proj)
	path := filepath.Join(prov.Paths.SystemdDir(), "ogs-shopfr-cron-purge.timer")
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(data, "RandomizedDelaySec=60\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	proj.Spec.Crons[0].Schedule = "0 5 * * *"
	s := etapeTimer(planTimers(t, prov, proj), "cron/timer/purge")
	if s == nil || !strings.Contains(s.Summary, "modifié hors ogs") {
		t.Fatalf("refus attendu : %+v", s)
	}
	if err := s.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("le refus doit nommer --force : %v", err)
	}

	prov.Force = true
	appliqueTimers(t, prov, proj)
	if !strings.Contains(lireUnite(t, prov, "ogs-shopfr-cron-purge.timer"), "5:0:00") {
		t.Error("le timer forcé doit porter le nouvel horaire")
	}
	if len(sauvegardes(t, prov, path)) != 1 {
		t.Error("l'original retouché doit être sauvegardé")
	}
}

// L'activation s'observe (D105) : un timer lié mais arrêté est démarré, un
// timer réécrit est relancé pour relire son horaire, une tâche en échec n'est
// jamais relancée par l'apply.
func TestLActivationDesTimersSObserve(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{
		{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true"},
		{Name: "stats", Schedule: "0 5 * * *", Command: "/bin/false"},
	}
	appliqueTimers(t, prov, proj)
	sousSystemd(t)
	sd := &systemdTimers{unites: "ogs-shopfr-cron-purge.timer loaded inactive dead x\n" +
		"ogs-shopfr-cron-stats.timer loaded active waiting x\n" +
		"● ogs-shopfr-cron-stats.service loaded failed failed x\n" +
		"ogs-shopfr-cron-x@1.service loaded active running service déclaré\n"}
	prov.Exec = sd
	obs, err := prov.ObserveTimers(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	if !obs.Live || obs.Active["ogs-shopfr-cron-purge.timer"] || !obs.Active["ogs-shopfr-cron-stats.timer"] ||
		!obs.Failed["ogs-shopfr-cron-stats.service"] || len(obs.Failed) != 1 {
		t.Fatalf("observation : %+v", obs)
	}
	steps := planTimers(t, prov, proj)
	if s := etapeTimer(steps, "cron/activation/purge"); s == nil || s.Action != engine.Update || s.Critical {
		t.Errorf("démarrage non critique attendu : %+v", s)
	}
	if s := etapeTimer(steps, "cron/activation/stats"); s == nil || s.Mutates() {
		t.Errorf("une tâche en échec n'est pas relancée par l'apply : %+v", s)
	}

	// Horaire réécrit : le timer actif est relancé, la tâche n'est pas lancée.
	proj.Spec.Crons[1].Schedule = "0 6 * * *"
	sd.appels = nil
	appliqueTimers(t, prov, proj)
	if !sd.a("restart", "ogs-shopfr-cron-stats.timer") {
		t.Errorf("relance du timer attendue : %v", sd.appels)
	}
	if sd.a("start", "ogs-shopfr-cron-stats.service") {
		t.Error("la tâche ne doit pas être lancée par l'apply")
	}
}

func TestLockFalseEstSignaleSansEffet(t *testing.T) {
	prov, proj := fixture(t)
	off := false
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true", Lock: &off}}
	s := etapeTimer(planTimers(t, prov, proj), "cron/service/purge")
	if s == nil || !strings.Contains(s.Summary, "« lock: false » sans effet") {
		t.Errorf("signalement attendu : %+v", s)
	}
}

// Un nom valide sous cron mais refusé dans un nom d'unité est échappé, jamais
// refusé : « site create » tire le nom d'une tâche de sa commande.
func TestLeNomDUneTacheEstEchappeDansLeNomDesUnites(t *testing.T) {
	for name, want := range map[string]string{
		"purge-1_a:b": "ogs-shopfr-cron-purge-1_a:b.timer",
		"tâche":       `ogs-shopfr-cron-t\xc3\xa2che.timer`,
		"a@b":         `ogs-shopfr-cron-a\x40b.timer`,
		"a+b":         `ogs-shopfr-cron-a\x2bb.timer`,
	} {
		if got := TimerUnit("shopfr", name); got != want {
			t.Errorf("%s : %s, attendu %s", name, got, want)
		}
	}
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "tâche", Schedule: "0 4 * * *", Command: "/bin/true"}}
	appliqueTimers(t, prov, proj)
	lireUnite(t, prov, `ogs-shopfr-cron-t\xc3\xa2che.service`)
	if _, err := os.Lstat(filepath.Join(prov.Paths.SystemdDir(), "timers.target.wants", `ogs-shopfr-cron-t\xc3\xa2che.timer`)); err != nil {
		t.Error(err)
	}
}
