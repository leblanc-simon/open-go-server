package validate

import (
	"strings"
	"testing"

	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
)

// multi rend un projet Symfony normalisé à deux instances (D143).
func multi(t *testing.T) *model.Project {
	t.Helper()
	p := newProject(t, "app.example", naming.EnvProd, model.KindSymfony)
	pool := p.Spec.PHP.Pools[0]
	p.Spec.PHP.Pools, p.Spec.Web.VHosts, p.Spec.Certificates = nil, nil, nil
	p.AddInstance(model.Instance{Name: "un", Domains: []string{"un.example"}}, pool, nil)
	p.AddInstance(model.Instance{Name: "deux", Domains: []string{"deux.example"}}, pool, nil)
	return p
}

func TestProjectAccepteUnProjetMultiInstances(t *testing.T) {
	if err := Project(multi(t), "/home"); err != nil {
		t.Fatalf("projet multi-instances refusé : %v", err)
	}
}

func TestProjectRefuseLesInstancesMalFormees(t *testing.T) {
	for _, c := range []struct {
		nom    string
		change func(p *model.Project)
		motif  string
	}{
		{"nom invalide", func(p *model.Project) { p.Spec.Instances[0].Name = "Un-1" }, "nom d'instance"},
		{"nom en double", func(p *model.Project) { p.Spec.Instances[1].Name = "un" }, "déclarée deux fois"},
		{"domaine partagé", func(p *model.Project) { p.Spec.Instances[1].Domains = []string{"UN.example."} }, "déjà servi"},
		{"sans domaine", func(p *model.Project) { p.Spec.Instances[1].Domains = nil }, "au moins un domaine"},
		{"variable réservée", func(p *model.Project) {
			p.Spec.Instances[0].Env = map[string]string{"DATABASE_URL": "x"}
		}, "posée par ogs"},
		{"valeur sur deux lignes", func(p *model.Project) {
			p.Spec.Instances[0].Env = map[string]string{"X": "a\nb"}
		}, "une seule ligne"},
		{"type non Symfony", func(p *model.Project) { p.Spec.App.Kind = model.KindPHPPlain }, "réservé au type"},
		{"projet adopté", func(p *model.Project) {
			p.Metadata.Labels = map[string]string{"adopted": "true"}
		}, "adopté"},
		{"vhost sur le pool d'une autre instance", func(p *model.Project) {
			p.Spec.Web.VHosts[0].Pool = "deux"
		}, "doit employer son pool"},
		{"pool manquant", func(p *model.Project) { p.Spec.PHP.Pools = p.Spec.PHP.Pools[1:] }, "aucun pool"},
		{"rattachement à une instance absente", func(p *model.Project) {
			p.Spec.Databases = append(p.Spec.Databases, model.Database{Engine: "mysql", Name: "x", User: "x", Instance: "trois"})
		}, "n'est pas déclarée"},
		{"nom dérivé en collision", func(p *model.Project) {
			non := false
			p.Spec.Crons = []model.CronJob{
				{Name: "purge", Schedule: "0 3 * * *", Command: "true"},
				{Name: "purge-un", Schedule: "0 3 * * *", Command: "true", PerInstance: &non},
			}
		}, "deux tâches tournent"},
	} {
		t.Run(c.nom, func(t *testing.T) {
			p := multi(t)
			c.change(p)
			err := Project(p, "/home")
			if err == nil || !strings.Contains(err.Error(), c.motif) {
				t.Errorf("attendu un refus « %s », obtenu : %v", c.motif, err)
			}
		})
	}
}

func TestProjectRefusePerInstanceSansInstance(t *testing.T) {
	p := newProject(t, "solo.example", naming.EnvProd, model.KindSymfony)
	non := false
	p.Spec.Crons = []model.CronJob{{Name: "purge", Schedule: "0 3 * * *", Command: "true", PerInstance: &non}}
	if err := Project(p, "/home"); err == nil || !strings.Contains(err.Error(), "perInstance") {
		t.Errorf("perInstance sans instance accepté : %v", err)
	}
	q := newProject(t, "solo2.example", naming.EnvProd, model.KindSymfony)
	q.Spec.PHP.Pools[0].Instance = "un"
	if err := Project(q, "/home"); err == nil || !strings.Contains(err.Error(), "aucune instance") {
		t.Errorf("pool rattaché sans instance accepté : %v", err)
	}
}
