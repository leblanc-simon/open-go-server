package instance

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"leblanc.io/open-go-server/internal/config"
	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
)

const secret = "p@ss'w0rd$x"

func projet(t *testing.T) *model.Project {
	t.Helper()
	p := model.New("app.example", naming.EnvProd, model.KindSymfony)
	if err := p.Normalize("/home", "prep.example"); err != nil {
		t.Fatal(err)
	}
	pool := p.Spec.PHP.Pools[0]
	p.Spec.PHP.Pools, p.Spec.Web.VHosts, p.Spec.Certificates = nil, nil, nil
	p.AddInstance(model.Instance{Name: "un", Domains: []string{"un.example"},
		Env: map[string]string{"APP_NAME": "Cabinet Un", "TENANT": "un"}}, pool, nil)
	p.AddInstance(model.Instance{Name: "deux", Domains: []string{"deux.example"}}, pool, nil)
	return p
}

func fournisseur(t *testing.T, missing ...string) *Provider {
	t.Helper()
	return &Provider{
		Paths: config.NewPaths(t.TempDir()),
		Secrets: func(_ context.Context, _ *model.Project, inst string) (map[string]string, []string) {
			if len(missing) > 0 {
				return nil, missing
			}
			return map[string]string{model.DatabaseURLVar: "mysql://appexample_" + inst + ":" + secret + "@localhost/x"}, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) },
	}
}

func appliquer(t *testing.T, steps []*engine.Step) {
	t.Helper()
	for _, s := range steps {
		if s.Action == engine.NoOp {
			continue
		}
		if err := s.Apply(context.Background()); err != nil {
			t.Fatalf("%s : %v", s.Summary, err)
		}
	}
}

func TestEnvFileValue(t *testing.T) {
	for in, want := range map[string]string{
		"simple":            "simple",
		"mysql://u:p@h/b?x": "mysql://u:p@h/b?x",
		"":                  "''",
		"deux mots":         "'deux mots'",
		"$HOME":             "'$HOME'",
		`l'apostrophe $x`:   `"l'apostrophe \$x"`,
		`a"b\c` + "`":       `'a"b\c` + "`'",
	} {
		if got := EnvFileValue(in); got != want {
			t.Errorf("EnvFileValue(%q) = %s, attendu %s", in, got, want)
		}
	}
}

func TestPlanEcritLesDeuxFichiersEn0600(t *testing.T) {
	p := projet(t)
	prov := fournisseur(t)
	steps, err := prov.Plan(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || steps[0].Action != engine.Create || steps[0].Critical {
		t.Fatalf("une étape non critique de création par instance attendue : %+v", steps)
	}
	diff, _ := steps[0].Diff()
	if strings.Contains(diff, secret) || !strings.Contains(diff, "+ DATABASE_URL (valeur masquée)") {
		t.Errorf("le diff doit masquer les valeurs :\n%s", diff)
	}
	appliquer(t, steps)

	envPath := prov.Paths.InstanceEnvFile(p.ID(), "un")
	fpmPath := prov.Paths.InstanceFPMFile(p.ID(), "un")
	for _, path := range []string{envPath, fpmPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s en %o, attendu 0600", path, info.Mode().Perm())
		}
	}
	env, _ := os.ReadFile(envPath)
	for _, want := range []string{
		"APP_NAME='Cabinet Un'\n", "TENANT=un\n", "OGS_INSTANCE=un\n",
		"APP_CACHE_DIR=" + filepath.Join(p.Spec.Layout.Root, "www/var/instances/un/cache") + "\n",
		"APP_LOG_DIR=" + filepath.Join(p.Spec.Layout.Root, "www/var/instances/un/log") + "\n",
		`DATABASE_URL="mysql://appexample_un:p@ss'w0rd\$x@localhost/x"`,
	} {
		if !strings.Contains(string(env), want) {
			t.Errorf("fichier systemd sans %q :\n%s", want, env)
		}
	}
	fpm, _ := os.ReadFile(fpmPath)
	if !strings.Contains(string(fpm), "env[OGS_INSTANCE] = un") || !strings.Contains(string(fpm), "env[DATABASE_URL]") {
		t.Errorf("fichier FPM incomplet :\n%s", fpm)
	}
	if other, _ := os.ReadFile(prov.Paths.InstanceEnvFile(p.ID(), "deux")); strings.Contains(string(other), "TENANT") {
		t.Error("les variables d'une instance ne doivent pas passer à l'autre")
	}

	// Rien ne change : le plan suivant est vide.
	steps, err = prov.Plan(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Action != engine.NoOp {
			t.Errorf("plan non vide après application : %s", s.Summary)
		}
	}
}

func TestUnFichierRetoucheEstRefuseSansForce(t *testing.T) {
	p := projet(t)
	prov := fournisseur(t)
	steps, _ := prov.Plan(context.Background(), p)
	appliquer(t, steps)
	envPath := prov.Paths.InstanceEnvFile(p.ID(), "un")
	data, _ := os.ReadFile(envPath)
	if err := os.WriteFile(envPath, append(data, "AJOUT=1\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	steps, _ = prov.Plan(context.Background(), p)
	if err := steps[0].Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("fichier retouché écrasé sans --force : %v", err)
	}
	prov.Force = true
	steps, _ = prov.Plan(context.Background(), p)
	appliquer(t, steps)
	if data, _ := os.ReadFile(envPath); strings.Contains(string(data), "AJOUT") {
		t.Error("--force n'a pas réécrit le fichier")
	}
}

func TestUnSecretManquantEcritLeFichierEtLeSignale(t *testing.T) {
	p := projet(t)
	prov := fournisseur(t, model.DatabaseURLVar)
	steps, _ := prov.Plan(context.Background(), p)
	if !strings.Contains(steps[0].Summary, "secrets relus") {
		t.Errorf("résumé : %s", steps[0].Summary)
	}
	err := steps[0].Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), model.DatabaseURLVar) {
		t.Errorf("secret manquant non signalé : %v", err)
	}
	if _, err := os.Stat(prov.Paths.InstanceEnvFile(p.ID(), "un")); err != nil {
		t.Errorf("le fichier doit être écrit sans le secret : %v", err)
	}
	// Le plan suivant le reprend tant que le secret manque.
	steps, _ = prov.Plan(context.Background(), p)
	if steps[0].Action == engine.NoOp {
		t.Error("un secret manquant ne doit pas laisser l'étape conforme")
	}
}

func TestCompensationRendLesFichiers(t *testing.T) {
	p := projet(t)
	prov := fournisseur(t)
	steps, _ := prov.Plan(context.Background(), p)
	appliquer(t, steps)
	if err := steps[0].Compensate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(prov.Paths.InstanceEnvFile(p.ID(), "un")); !os.IsNotExist(err) {
		t.Error("la compensation d'une création doit retirer le fichier")
	}
}

func TestPlanStaleRetireLesFichiersDUneInstanceRetiree(t *testing.T) {
	p := projet(t)
	prov := fournisseur(t)
	steps, _ := prov.Plan(context.Background(), p)
	appliquer(t, steps)
	// Un fichier d'un autre projet au préfixe voisin n'est jamais retiré.
	voisin := filepath.Join(prov.Paths.EnvFilesDir(), p.ID()+".deux.notes")
	if err := os.WriteFile(voisin, []byte("à moi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.RemoveInstance("deux")
	stale, err := prov.PlanStale(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 2 {
		t.Fatalf("deux retraits attendus : %+v", stale)
	}
	appliquer(t, stale)
	for _, path := range []string{prov.Paths.InstanceEnvFile(p.ID(), "deux"), prov.Paths.InstanceFPMFile(p.ID(), "deux")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s resté", path)
		}
	}
	if _, err := os.Stat(prov.Paths.InstanceEnvFile(p.ID(), "un")); err != nil {
		t.Error("les fichiers de l'instance restante doivent rester")
	}
	if _, err := os.Stat(voisin); err != nil {
		t.Error("un fichier non géré ne doit jamais partir")
	}
	if files := prov.Files(p); len(files) != 2 {
		t.Errorf("Files : %v", files)
	}
}
