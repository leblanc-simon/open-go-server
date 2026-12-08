package model

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// Variables qu'ogs pose dans l'environnement de chaque instance (D143). Elles ne
// se déclarent pas dans spec.instances[].env : celle d'ogs l'emporterait sans
// un mot, comme PORT pour une application supervisée (D141).
const (
	// InstanceVar nomme l'instance.
	InstanceVar = "OGS_INSTANCE"
	// CacheDirVar et LogDirVar donnent à chaque instance son cache et ses
	// journaux applicatifs : le MicroKernelTrait de Symfony les lit, et trois
	// instances d'un même code partageraient sinon var/cache — pools de cache
	// applicatifs compris — et var/log.
	CacheDirVar = "APP_CACHE_DIR"
	LogDirVar   = "APP_LOG_DIR"
	// DatabaseURLVar porte la chaîne de connexion de la base de l'instance.
	DatabaseURLVar = "DATABASE_URL"
	// MessengerDSNVar porte celle de son vhost AMQP.
	MessengerDSNVar = "MESSENGER_TRANSPORT_DSN"
)

// InstanceEnvKeys énumère les variables qu'ogs pose pour une instance.
var InstanceEnvKeys = []string{InstanceVar, CacheDirVar, LogDirVar, DatabaseURLVar, MessengerDSNVar}

// HasInstances dit si le projet est multi-instances (D143).
func (p *Project) HasInstances() bool { return len(p.Spec.Instances) > 0 }

// InstanceNamed rend l'instance de ce nom.
func (p *Project) InstanceNamed(name string) (Instance, bool) {
	for _, inst := range p.Spec.Instances {
		if inst.Name == name {
			return inst, true
		}
	}
	return Instance{}, false
}

// InstanceNames rend les noms des instances, dans l'ordre de la déclaration.
func (p *Project) InstanceNames() []string {
	out := make([]string, 0, len(p.Spec.Instances))
	for _, inst := range p.Spec.Instances {
		out = append(out, inst.Name)
	}
	return out
}

// InstanceCertificateName nomme le certificat d'une instance. Le tiret ne
// figure dans aucun identifiant de projet : le nom ne peut pas être celui du
// certificat implicite d'un autre projet, réservé à son identifiant.
func InstanceCertificateName(id, instance string) string { return id + "-" + instance }

// InstanceDerivedName nomme la tâche ou le service qu'une déclaration commune
// fait naître pour une instance.
func InstanceDerivedName(name, instance string) string { return name + "-" + instance }

// InstanceAppDir rend le répertoire applicatif d'une instance, sous le var/ du
// code : cache et journaux de Symfony y vivent (CacheDirVar, LogDirVar).
func (p *Project) InstanceAppDir(instance string) string {
	return filepath.Join(p.Spec.Layout.Root, "www", "var", "instances", instance)
}

// perInstance lit le champ « perInstance » : absent, vrai.
func perInstance(v *bool) bool { return v == nil || *v }

// ExpandedCrons rend les tâches telles qu'elles tournent : celles d'un projet
// multi-instances le sont une fois par instance, sous le nom
// « <tâche>-<instance> », sauf « perInstance: false ». Le journal déclaré reçoit
// le même suffixe : deux instances n'écrivent jamais le même fichier.
func (p *Project) ExpandedCrons() []CronJob {
	if !p.HasInstances() {
		return p.Spec.Crons
	}
	var out []CronJob
	for _, c := range p.Spec.Crons {
		if !perInstance(c.PerInstance) {
			out = append(out, c)
			continue
		}
		for _, inst := range p.Spec.Instances {
			d := c
			d.Name = InstanceDerivedName(c.Name, inst.Name)
			d.Instance = inst.Name
			if c.Log != "" {
				ext := filepath.Ext(c.Log)
				d.Log = strings.TrimSuffix(c.Log, ext) + "-" + inst.Name + ext
			}
			out = append(out, d)
		}
	}
	return out
}

// ExpandedServices rend les services tels qu'ils tournent : ceux d'un projet
// multi-instances le sont une fois par instance, sous le nom
// « <service>-<instance> », sauf « perInstance: false ».
func (p *Project) ExpandedServices() []Service {
	if !p.HasInstances() {
		return p.Spec.Services
	}
	var out []Service
	for _, s := range p.Spec.Services {
		if !perInstance(s.PerInstance) {
			out = append(out, s)
			continue
		}
		for _, inst := range p.Spec.Instances {
			d := s
			d.Name = InstanceDerivedName(s.Name, inst.Name)
			d.Instance = inst.Name
			d.Params = maps.Clone(s.Params)
			out = append(out, d)
		}
	}
	return out
}

// DeclaredCron rend le nom de la tâche déclarée dont dérive une tâche, et son
// instance ; une tâche commune se rend telle quelle.
func (p *Project) DeclaredCron(name string) (declared, instance string) {
	for _, c := range p.ExpandedCrons() {
		if c.Name == name && c.Instance != "" {
			return strings.TrimSuffix(name, "-"+c.Instance), c.Instance
		}
	}
	return name, ""
}

// AMQPDeclarations rend les vhosts AMQP que le projet déclare : spec.amqp, ou,
// pour un projet multi-instances, un vhost et un compte par instance,
// « <vhost>_<instance> » et « <compte>_<instance> », qui reprennent chacun la
// topologie de spec.amqp (D143). Les files d'une instance ne voient jamais les
// messages d'une autre.
func (p *Project) AMQPDeclarations() []*AMQP {
	spec := p.Spec.AMQP
	if spec == nil {
		return nil
	}
	if !p.HasInstances() {
		return []*AMQP{spec}
	}
	out := make([]*AMQP, 0, len(p.Spec.Instances))
	for _, inst := range p.Spec.Instances {
		out = append(out, InstanceAMQP(spec, inst.Name))
	}
	return out
}

// InstanceAMQP dérive la déclaration AMQP d'une instance de celle du projet.
func InstanceAMQP(spec *AMQP, instance string) *AMQP {
	d := *spec
	d.Vhost = spec.Vhost + "_" + instance
	d.User = spec.User + "_" + instance
	d.Permissions = maps.Clone(spec.Permissions)
	d.Exchanges = slices.Clone(spec.Exchanges)
	d.Queues = slices.Clone(spec.Queues)
	d.Bindings = slices.Clone(spec.Bindings)
	d.Policies = slices.Clone(spec.Policies)
	return &d
}

// InstanceAMQP rend la déclaration AMQP d'une instance, nil si le projet n'en
// porte pas.
func (p *Project) InstanceAMQP(instance string) *AMQP {
	if p.Spec.AMQP == nil {
		return nil
	}
	return InstanceAMQP(p.Spec.AMQP, instance)
}

// InstanceDatabase rend la base rattachée à une instance.
func (p *Project) InstanceDatabase(instance string) (Database, bool) {
	for _, d := range p.Spec.Databases {
		if d.Instance == instance {
			return d, true
		}
	}
	return Database{}, false
}

// InstancePool rend le pool rattaché à une instance.
func (p *Project) InstancePool(instance string) (Pool, bool) {
	for _, pool := range p.Spec.PHP.Pools {
		if pool.Instance == instance {
			return pool, true
		}
	}
	return Pool{}, false
}

// syncInstances recalcule, pour un projet multi-instances, ce qui se déduit des
// instances : les domaines du projet — le premier domaine de la première
// instance en principal, tous les autres en alias —, ceux du vhost et du
// certificat rattachés à chacune. Les déclarer à la main n'aurait aucun sens :
// la normalisation les remplace.
func (p *Project) syncInstances() {
	if !p.HasInstances() {
		return
	}
	var domains []Domain
	for _, inst := range p.Spec.Instances {
		for _, d := range inst.Domains {
			role := "alias"
			if len(domains) == 0 {
				role = "primary"
			}
			domains = append(domains, Domain{Name: d, Role: role})
		}
	}
	p.Spec.Domains = domains
	for i := range p.Spec.Web.VHosts {
		if inst, ok := p.InstanceNamed(p.Spec.Web.VHosts[i].Instance); ok {
			p.Spec.Web.VHosts[i].Domains = slices.Clone(inst.Domains)
		}
	}
	for i := range p.Spec.Certificates {
		if inst, ok := p.InstanceNamed(p.Spec.Certificates[i].Instance); ok {
			p.Spec.Certificates[i].Domains = slices.Clone(inst.Domains)
		}
	}
}

// AddInstance ajoute une instance et ce qui la sert : vhost, pool, certificat
// (sauf projet en HTTP seul) et, si engine n'est pas vide, sa base. Le pool
// reprend la version et le preset du premier pool déclaré. La base est décrite
// par l'appelant, qui connaît le nommage du provider (db.InstanceDatabase).
func (p *Project) AddInstance(inst Instance, pool Pool, db *Database) {
	at, _ := p.AppType()
	p.Spec.Instances = append(p.Spec.Instances, inst)
	pool.Name = inst.Name
	pool.Instance = inst.Name
	pool.Number = ""
	p.Spec.PHP.Pools = append(p.Spec.PHP.Pools, pool)
	vh := VHost{
		Name: inst.Name, Instance: inst.Name, Template: at.VHostTemplate,
		Domains: slices.Clone(inst.Domains), Docroot: p.Spec.Layout.Docroot, Pool: inst.Name,
	}
	if p.Spec.Web.TLSDisabled() {
		vh.TLS = &TLS{Enabled: false}
	} else {
		cert := InstanceCertificateName(p.ID(), inst.Name)
		vh.TLS = &TLS{Enabled: true, Certificate: cert}
		p.Spec.Certificates = append(p.Spec.Certificates,
			Certificate{Name: cert, Instance: inst.Name, Domains: slices.Clone(inst.Domains)})
	}
	p.Spec.Web.VHosts = append(p.Spec.Web.VHosts, vh)
	if db != nil {
		d := *db
		d.Instance = inst.Name
		p.Spec.Databases = append(p.Spec.Databases, d)
	}
	p.syncInstances()
}

// RemoveInstance retire une instance et tout ce qui lui est rattaché. Rien n'est
// retiré du système ici : l'apply suivant retire le vhost, le pool, le
// certificat, les unités et le fichier de variables ; la base, comme toute base
// retirée de la déclaration, reste à « ogs db drop ».
func (p *Project) RemoveInstance(name string) bool {
	if _, ok := p.InstanceNamed(name); !ok {
		return false
	}
	p.Spec.Instances = slices.DeleteFunc(p.Spec.Instances, func(i Instance) bool { return i.Name == name })
	p.Spec.PHP.Pools = slices.DeleteFunc(p.Spec.PHP.Pools, func(x Pool) bool { return x.Instance == name })
	p.Spec.Web.VHosts = slices.DeleteFunc(p.Spec.Web.VHosts, func(x VHost) bool { return x.Instance == name })
	p.Spec.Certificates = slices.DeleteFunc(p.Spec.Certificates, func(x Certificate) bool { return x.Instance == name })
	p.Spec.Databases = slices.DeleteFunc(p.Spec.Databases, func(x Database) bool { return x.Instance == name })
	p.syncInstances()
	return true
}
