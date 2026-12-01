package cron

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
)

// D140, migration : le premier apply pose les timers et retire le fichier de
// /etc/cron.d ; aucun timer ne démarre tant que ce fichier subsiste.

// ancienFichier pose le fichier cron qu'écrivait ogs avant D140.
func ancienFichier(t *testing.T, prov *Provider, proj *model.Project) string {
	t.Helper()
	jobs, err := prov.jobs(proj)
	if err != nil {
		t.Fatal(err)
	}
	body := "SHELL=/bin/sh\nMAILTO=\"\"\n"
	for _, j := range jobs {
		body += j.Schedule + " " + proj.Spec.User.Name + " " + j.Command + " >> " + j.Log + " 2>&1\n"
	}
	content := fs.Render(fs.Header{Project: proj.ID(), Resource: "cron/" + proj.ID(), Generated: prov.now()},
		[]byte(body), "#")
	path := prov.Path(proj.ID())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func executer(t *testing.T, proj *model.Project, steps []*engine.Step) *engine.Report {
	t.Helper()
	plan := &engine.Plan{Project: proj.ID()}
	for _, s := range steps {
		plan.Add(s)
	}
	res, err := engine.Execute(context.Background(), plan, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func lien(prov *Provider, name string) string {
	return filepath.Join(prov.Paths.SystemdDir(), "timers.target.wants", name)
}

func TestLaMigrationRetireLeFichierCronAvantDActiverLesTimers(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 3 * * *", Command: "bin/console app:purge"}}
	path := ancienFichier(t, prov, proj)

	steps, err := prov.Plan(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	retrait, activation := -1, -1
	for i, s := range steps {
		switch s.Resource {
		case "cron/shopfr":
			retrait = i
		case "cron/activation/purge":
			activation = i
		case "cron/timer/purge":
			if !strings.Contains(s.Summary, "désormais dans Europe/Paris") {
				t.Errorf("le timer doit annoncer le nouveau fuseau : %s", s.Summary)
			}
		}
	}
	if retrait < 0 || activation < 0 || retrait > activation {
		t.Fatalf("le fichier cron doit partir avant l'activation (%d, %d)", retrait, activation)
	}
	executer(t, proj, steps)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("fichier cron resté : %v", err)
	}
	if _, err := os.Lstat(lien(prov, "ogs-shopfr-cron-purge.timer")); err != nil {
		t.Errorf("timer non activé : %v", err)
	}
	// Une fois le fichier parti, plus aucune annonce de fuseau.
	steps, err = prov.Plan(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Mutates() {
			t.Errorf("second plan : %s %s", s.Resource, s.Summary)
		}
	}
}

func TestUnFichierCronRetoucheRetientLesTimers(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 3 * * *", Command: "bin/console app:purge"}}
	path := ancienFichier(t, prov, proj)
	data, _ := os.ReadFile(path)
	retouche := append(data, "0 4 * * * shopfr /srv/sauvegarde.sh\n"...)
	if err := os.WriteFile(path, retouche, 0o644); err != nil {
		t.Fatal(err)
	}

	steps, err := prov.Plan(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	res := executer(t, proj, steps)
	if got, _ := os.ReadFile(path); string(got) != string(retouche) {
		t.Fatal("fichier retouché retiré sans --force")
	}
	if _, err := os.Lstat(lien(prov, "ogs-shopfr-cron-purge.timer")); !os.IsNotExist(err) {
		t.Errorf("un timer ne doit pas démarrer tant que le fichier cron subsiste : %v", err)
	}
	var motif string
	for _, o := range res.Outcomes {
		if o.Step.Resource == "cron/activation/purge" && o.Err != nil {
			motif = o.Err.Error()
		}
	}
	if !strings.Contains(motif, "subsiste") || !strings.Contains(motif, "--force") {
		t.Errorf("l'activation retenue doit nommer le fichier et --force : %q", motif)
	}

	prov.Force = true
	steps, err = prov.Plan(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	executer(t, proj, steps)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("le fichier doit partir sous --force : %v", err)
	}
	if len(sauvegardes(t, prov, path)) != 1 {
		t.Error("le fichier retouché doit être sauvegardé")
	}
	if _, err := os.Lstat(lien(prov, "ogs-shopfr-cron-purge.timer")); err != nil {
		t.Errorf("timer non activé après le retrait : %v", err)
	}
}

func TestUnFichierCronEtrangerRetientLesTimers(t *testing.T) {
	prov, proj := fixture(t)
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 3 * * *", Command: "/bin/true"}}
	path := prov.Path(proj.ID())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("0 3 * * * root /bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prov.Force = true
	executer(t, proj, mustPlan(t, prov, proj))
	if _, err := os.Stat(path); err != nil {
		t.Errorf("un fichier étranger ne part jamais : %v", err)
	}
	if _, err := os.Lstat(lien(prov, "ogs-shopfr-cron-purge.timer")); !os.IsNotExist(err) {
		t.Errorf("timer activé à côté d'un fichier cron : %v", err)
	}
}

func mustPlan(t *testing.T, prov *Provider, proj *model.Project) []*engine.Step {
	t.Helper()
	steps, err := prov.Plan(context.Background(), proj)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func TestLAnnonceDuDecalage(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got := shiftNotice("0 3 * * *", "Europe/Paris", now)
	if !strings.Contains(got, "(UTC)") || !strings.Contains(got, "1 h plus tôt en hiver, 2 h plus tôt en été") {
		t.Errorf("de l'UTC vers Paris : %s", got)
	}
	if got := shiftNotice("0 3 * * *", "UTC", now); !strings.HasSuffix(got, "à la même heure") {
		t.Errorf("d'UTC à UTC : %s", got)
	}
	if got := shiftNotice("0 3 * * *", "America/New_York", now); !strings.Contains(got, "5 h plus tard en hiver, 4 h plus tard en été") {
		t.Errorf("vers New York : %s", got)
	}
}
