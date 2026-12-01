package cron

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"leblanc.io/open-go-server/internal/model"
)

// D142 : « ogs cron run » démarre le service de la tâche, « ogs cron logs » lit
// son journal.

func tacheEssai(proj *model.Project) {
	proj.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 4 * * *", Command: "/bin/true"}}
}

func TestPrepareRunDesigneLeServiceEtSonJournal(t *testing.T) {
	prov, proj := fixture(t)
	tacheEssai(proj)

	if _, err := prov.PrepareRun(proj, "purge"); !errors.Is(err, ErrUnitAbsent) {
		t.Fatalf("avant l'apply, l'unité est absente : %v", err)
	}
	if _, err := prov.PrepareRun(proj, "autre"); err == nil {
		t.Fatal("une tâche non déclarée doit être refusée")
	}

	appliqueTimers(t, prov, proj)
	ex, err := prov.PrepareRun(proj, "purge")
	if err != nil {
		t.Fatal(err)
	}
	if ex.Unit != "ogs-shopfr-cron-purge.service" || ex.Drift != "" {
		t.Errorf("exécution : %+v", ex)
	}
	if want := filepath.Join(proj.Spec.Layout.LogDir, "cron-purge.log"); ex.Log != want {
		t.Errorf("journal : %q, attendu %q", ex.Log, want)
	}

	// Une déclaration changée sans apply : c'est l'unité en place qui tourne,
	// et son journal, pas celui de la déclaration.
	proj.Spec.Crons[0].Command = "/bin/false"
	proj.Spec.Crons[0].Log = "autre.log"
	ex, err = prov.PrepareRun(proj, "purge")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ex.Drift, "ne suit pas la déclaration") {
		t.Errorf("l'écart doit être nommé : %+v", ex)
	}
	if filepath.Base(ex.Log) != "cron-purge.log" {
		t.Errorf("le journal est celui de l'unité en place : %q", ex.Log)
	}
	if log, _ := prov.LogPath(proj, "purge"); filepath.Base(log) != "cron-purge.log" {
		t.Errorf("LogPath suit l'unité en place : %q", log)
	}
}

func TestPrepareRunRefuseUneUniteQuiNEstPasACetteTache(t *testing.T) {
	prov, proj := fixture(t)
	tacheEssai(proj)
	path := filepath.Join(prov.Paths.SystemdDir(), "ogs-shopfr-cron-purge.service")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// Sans en-tête : non gérée par ogs.
	if err := os.WriteFile(path, []byte("[Service]\nExecStart=/bin/sh -c id\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.PrepareRun(proj, "purge"); !errors.Is(err, ErrUnitForeign) {
		t.Fatalf("une unité non gérée ne doit pas être démarrée : %v", err)
	}
	// Marquée pour un autre projet.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	appliqueTimers(t, prov, proj)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(data, []byte("projet: shopfr"), []byte("projet: voisin"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.PrepareRun(proj, "purge"); !errors.Is(err, ErrUnitForeign) {
		t.Fatalf("une unité marquée pour un autre projet ne doit pas être démarrée : %v", err)
	}
}

func TestLExecutionPasseParSystemctl(t *testing.T) {
	prov, _ := fixture(t)
	sys := &systemdTimers{}
	prov.Exec = sys
	ctx := context.Background()
	if err := prov.StartAndWait(ctx, "ogs-shopfr-cron-purge.service"); err != nil {
		t.Fatal(err)
	}
	if err := prov.StopRun(ctx, "ogs-shopfr-cron-purge.service"); err != nil {
		t.Fatal(err)
	}
	for _, appel := range [][]string{
		{"start", "--", "ogs-shopfr-cron-purge.service"},
		{"stop", "--", "ogs-shopfr-cron-purge.service"},
		{"reset-failed", "--", "ogs-shopfr-cron-purge.service"},
	} {
		if !sys.a(appel...) {
			t.Errorf("systemctl %v attendu, appels : %v", appel, sys.appels)
		}
	}
	for _, etat := range []string{"activating", "active", "deactivating"} {
		if !Running(etat) {
			t.Errorf("%s est une exécution en cours", etat)
		}
	}
	for _, etat := range []string{"inactive", "failed", ""} {
		if Running(etat) {
			t.Errorf("%s n'est pas une exécution en cours", etat)
		}
	}
}

func ecrireJournal(t *testing.T, path, texte string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(texte); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTailLogRendLesDernieresLignes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cron.log")
	ecrireJournal(t, path, "un\ndeux\ntrois\nquatre\n")
	for _, c := range []struct {
		n    int
		want string
	}{
		{0, ""}, {1, "quatre\n"}, {2, "trois\nquatre\n"}, {4, "un\ndeux\ntrois\nquatre\n"}, {10, "un\ndeux\ntrois\nquatre\n"},
	} {
		f, err := OpenLog(path)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		end, err := TailLog(f, c.n, &b)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if b.String() != c.want || end != int64(len("un\ndeux\ntrois\nquatre\n")) {
			t.Errorf("-n %d : %q (fin %d), attendu %q", c.n, b.String(), end, c.want)
		}
	}
	// Une dernière ligne sans fin de ligne compte pour une ligne.
	ecrireJournal(t, path, "cinq")
	f, err := OpenLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := TailLog(f, 2, &b); err != nil || b.String() != "quatre\ncinq" {
		t.Errorf("-n 2 : %q (%v)", b.String(), err)
	}
}

func TestTailLogNeRemontePasAuDelaDeSaBorne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cron.log")
	ecrireJournal(t, path, strings.Repeat("x", tailScanLimit+(64<<10)))
	f, err := OpenLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := TailLog(f, 1, &b); err != nil {
		t.Fatal(err)
	}
	if b.Len() > tailScanLimit+(64<<10) || b.Len() < tailScanLimit {
		t.Errorf("une ligne sans fin : %d octets lus, borne %d", b.Len(), tailScanLimit)
	}
}

func TestOpenLogNeSuitPasUnLien(t *testing.T) {
	dir := t.TempDir()
	cible := filepath.Join(dir, "secret")
	ecrireJournal(t, cible, "secret\n")
	lien := filepath.Join(dir, "cron.log")
	if err := os.Symlink(cible, lien); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenLog(lien); err == nil {
		_ = f.Close()
		t.Fatal("un lien ne doit pas être suivi")
	}
	if f, err := OpenLog(dir); err == nil {
		_ = f.Close()
		t.Fatal("un répertoire n'est pas un journal")
	}
	if size, err := LogSize(filepath.Join(dir, "absent.log")); err != nil || size != 0 {
		t.Errorf("journal absent : %d, %v", size, err)
	}
}

// tampon est un io.Writer sûr entre le suivi et le test qui le lit.
type tampon struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (t *tampon) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.b.Write(p)
}

func (t *tampon) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.b.String()
}

func attendreTexte(t *testing.T, out *tampon, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if out.String() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("suivi : %q, attendu %q", out.String(), want)
}

func TestFollowLogSuitAjoutsTroncatureEtRotation(t *testing.T) {
	old := followInterval
	followInterval = 10 * time.Millisecond
	t.Cleanup(func() { followInterval = old })

	dir := t.TempDir()
	path := filepath.Join(dir, "cron.log")
	ecrireJournal(t, path, "déjà là\n")
	out := &tampon{}
	ctx, cancel := context.WithCancel(context.Background())
	fini := make(chan error, 1)
	go func() { fini <- FollowLog(ctx, path, int64(len("déjà là\n")), out, nil) }()

	ecrireJournal(t, path, "a\n")
	attendreTexte(t, out, "a\n")
	// Troncature : la lecture reprend au début.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	ecrireJournal(t, path, "b\n")
	attendreTexte(t, out, "a\nb\n")
	// Rotation : l'ancien est achevé, le nouveau lu depuis son début.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	ecrireJournal(t, path+".1", "c\n")
	ecrireJournal(t, path, "d\n")
	attendreTexte(t, out, "a\nb\nc\nd\n")

	cancel()
	if err := <-fini; !errors.Is(err, context.Canceled) {
		t.Errorf("annulé, le suivi rend context.Canceled : %v", err)
	}
}

func TestFollowLogVideLeJournalALaFin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cron.log")
	out := &tampon{}
	done := make(chan struct{})
	fini := make(chan error, 1)
	// Le journal n'existe pas encore : il est attendu.
	go func() { fini <- FollowLog(context.Background(), path, 0, out, done) }()
	ecrireJournal(t, path, "sortie de la tâche\n")
	close(done)
	if err := <-fini; err != nil {
		t.Fatal(err)
	}
	if out.String() != "sortie de la tâche\n" {
		t.Errorf("dernier vidage : %q", out.String())
	}
}
