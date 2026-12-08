package model

import (
	"slices"
	"testing"

	"leblanc.io/open-go-server/internal/naming"
)

// multi rend un projet Symfony normalisé à trois instances, comme les pose
// « site create --instance » (D143).
func multi(t *testing.T) *Project {
	t.Helper()
	p := New("app.example", naming.EnvProd, KindSymfony)
	if err := p.Normalize("/home", "prep.example"); err != nil {
		t.Fatal(err)
	}
	pool := p.Spec.PHP.Pools[0]
	p.Spec.PHP.Pools = nil
	p.Spec.Web.VHosts = nil
	p.Spec.Certificates = nil
	for _, c := range []struct{ name, domain string }{
		{"alpha", "app.alpha.example"}, {"beta", "app.beta.example"}, {"gamma", "app.gamma.example"},
	} {
		db := &Database{Engine: "mysql", Name: p.ID() + "_" + c.name, User: p.ID() + "_" + c.name}
		p.AddInstance(Instance{Name: c.name, Domains: []string{c.domain}}, pool, db)
	}
	return p
}

func TestAddInstancePoseCeQuiSertLInstance(t *testing.T) {
	p := multi(t)
	if got := p.InstanceNames(); !slices.Equal(got, []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("instances : %v", got)
	}
	pool, ok := p.InstancePool("beta")
	if !ok || pool.Name != "beta" || pool.Number != "" {
		t.Errorf("pool de beta : %+v", pool)
	}
	var vh *VHost
	for i := range p.Spec.Web.VHosts {
		if p.Spec.Web.VHosts[i].Instance == "beta" {
			vh = &p.Spec.Web.VHosts[i]
		}
	}
	if vh == nil || vh.Pool != "beta" || !slices.Equal(vh.Domains, []string{"app.beta.example"}) {
		t.Fatalf("vhost de beta : %+v", vh)
	}
	if vh.TLS == nil || !vh.TLS.Enabled || vh.TLS.Certificate != InstanceCertificateName(p.ID(), "beta") {
		t.Errorf("le vhost doit désigner le certificat de son instance : %+v", vh.TLS)
	}
	if len(p.Spec.Certificates) != 3 {
		t.Errorf("un certificat par instance attendu : %+v", p.Spec.Certificates)
	}
	if db, ok := p.InstanceDatabase("gamma"); !ok || db.Instance != "gamma" {
		t.Errorf("base de gamma : %+v", db)
	}
	// Les domaines du projet se déduisent des instances : le premier en principal.
	want := []Domain{
		{Name: "app.alpha.example", Role: "primary"},
		{Name: "app.beta.example", Role: "alias"},
		{Name: "app.gamma.example", Role: "alias"},
	}
	if !slices.Equal(p.Spec.Domains, want) {
		t.Errorf("domaines : %+v", p.Spec.Domains)
	}
}

func TestRemoveInstanceRetireToutCeQuiLuiEstRattache(t *testing.T) {
	p := multi(t)
	if p.RemoveInstance("absente") {
		t.Error("une instance absente ne se retire pas")
	}
	if !p.RemoveInstance("beta") {
		t.Fatal("beta non retirée")
	}
	if _, ok := p.InstanceNamed("beta"); ok {
		t.Error("beta toujours déclarée")
	}
	for _, x := range p.Spec.PHP.Pools {
		if x.Instance == "beta" {
			t.Error("pool resté")
		}
	}
	for _, x := range p.Spec.Web.VHosts {
		if x.Instance == "beta" {
			t.Error("vhost resté")
		}
	}
	for _, x := range p.Spec.Certificates {
		if x.Instance == "beta" {
			t.Error("certificat resté")
		}
	}
	if _, ok := p.InstanceDatabase("beta"); ok {
		t.Error("base restée dans la déclaration")
	}
	for _, d := range p.Spec.Domains {
		if d.Name == "app.beta.example" {
			t.Error("domaine resté dans spec.domains")
		}
	}
}

func TestNormalizeRecalculeLesDomainesDesInstances(t *testing.T) {
	p := multi(t)
	p.Spec.Instances[1].Domains = []string{"neuf.example", "www.neuf.example"}
	if err := p.Normalize("/home", "prep.example"); err != nil {
		t.Fatal(err)
	}
	for _, vh := range p.Spec.Web.VHosts {
		if vh.Instance == "beta" && !slices.Equal(vh.Domains, []string{"neuf.example", "www.neuf.example"}) {
			t.Errorf("domaines du vhost non recalculés : %v", vh.Domains)
		}
	}
	for _, c := range p.Spec.Certificates {
		if c.Instance == "beta" && !slices.Equal(c.Domains, []string{"neuf.example", "www.neuf.example"}) {
			t.Errorf("domaines du certificat non recalculés : %v", c.Domains)
		}
	}
}

func TestExpandedCronsEtServicesParInstance(t *testing.T) {
	p := multi(t)
	non := false
	p.Spec.Crons = []CronJob{
		{Name: "purge", Schedule: "0 3 * * *", Command: "bin/console purge", Log: "purge.log"},
		{Name: "commune", Schedule: "0 4 * * *", Command: "bin/console x", PerInstance: &non},
	}
	p.Spec.Services = []Service{
		{Name: "async", Params: map[string]string{"transport": "async"}},
		{Name: "seul", PerInstance: &non},
	}
	var names, logs []string
	for _, c := range p.ExpandedCrons() {
		names = append(names, c.Name)
		logs = append(logs, c.Log)
	}
	if !slices.Equal(names, []string{"purge-alpha", "purge-beta", "purge-gamma", "commune"}) {
		t.Errorf("tâches : %v", names)
	}
	if !slices.Equal(logs, []string{"purge-alpha.log", "purge-beta.log", "purge-gamma.log", ""}) {
		t.Errorf("journaux : %v", logs)
	}
	if d, inst := p.DeclaredCron("purge-beta"); d != "purge" || inst != "beta" {
		t.Errorf("DeclaredCron : %q %q", d, inst)
	}
	if d, inst := p.DeclaredCron("commune"); d != "commune" || inst != "" {
		t.Errorf("DeclaredCron d'une tâche commune : %q %q", d, inst)
	}
	svcs := p.ExpandedServices()
	if len(svcs) != 4 || svcs[0].Name != "async-alpha" || svcs[0].Instance != "alpha" || svcs[3].Name != "seul" {
		t.Fatalf("services : %+v", svcs)
	}
	// Les paramètres sont copiés : en modifier un ne touche pas les autres.
	svcs[0].Params["transport"] = "x"
	if svcs[1].Params["transport"] != "async" || p.Spec.Services[0].Params["transport"] != "async" {
		t.Error("paramètres partagés entre instances")
	}
}

func TestAMQPDeclarationsUnVhostParInstance(t *testing.T) {
	p := multi(t)
	if p.AMQPDeclarations() != nil {
		t.Error("sans spec.amqp, aucune déclaration")
	}
	p.Spec.AMQP = &AMQP{Vhost: "appexample", User: "appexample", Queues: []Queue{{Name: "q"}}}
	decls := p.AMQPDeclarations()
	if len(decls) != 3 || decls[1].Vhost != "appexample_beta" || decls[1].User != "appexample_beta" {
		t.Fatalf("déclarations : %+v", decls)
	}
	decls[0].Queues[0].Name = "modifiée"
	if p.Spec.AMQP.Queues[0].Name != "q" {
		t.Error("la topologie de spec.amqp ne doit pas être partagée")
	}
	// Un projet sans instance garde sa seule déclaration.
	q := New("solo.example", naming.EnvProd, KindSymfony)
	q.Spec.AMQP = &AMQP{Vhost: "soloexample"}
	if d := q.AMQPDeclarations(); len(d) != 1 || d[0] != q.Spec.AMQP {
		t.Errorf("projet sans instance : %+v", d)
	}
}
