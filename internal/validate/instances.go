package validate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
)

// reInstanceName borne le nom d'une instance (D143) : il suffixe un compte de
// base (« <id>_<instance> », 32 caractères sous MySQL), un vhost AMQP, un pool,
// un certificat, des noms d'unités et de journaux. Ni tiret ni souligné : le nom
// dérivé d'une tâche, « <tâche>-<instance> », se relit sans ambiguïté.
var reInstanceName = regexp.MustCompile(`^[a-z][a-z0-9]{0,11}$`)

// InstanceNameProblem dit pourquoi un nom d'instance est refusé, vide s'il est admis.
func InstanceNameProblem(name string) string {
	if !reInstanceName.MatchString(name) {
		return fmt.Sprintf("nom d'instance %q invalide : attendu [a-z][a-z0-9]{0,11}", name)
	}
	return ""
}

// validateInstances contrôle un projet multi-instances (D143). La clé est neuve :
// la juger au chargement ne rend invalide aucune déclaration antérieure, que le
// décodage strict refusait.
func validateInstances(p *model.Project, adopted bool, add func(string, string, ...any)) {
	tagged := func(field, kind, instance string) {
		if instance == "" {
			return
		}
		if !p.HasInstances() {
			add(field, "%s rattaché à l'instance %q, mais le projet ne déclare aucune instance", kind, instance)
		} else if _, ok := p.InstanceNamed(instance); !ok {
			add(field, "%s rattaché à l'instance %q, qui n'est pas déclarée", kind, instance)
		}
	}
	for i, vh := range p.Spec.Web.VHosts {
		tagged(fmt.Sprintf("spec.web.vhosts[%d].instance", i), "vhost", vh.Instance)
	}
	for i, pool := range p.Spec.PHP.Pools {
		tagged(fmt.Sprintf("spec.php.pools[%d].instance", i), "pool", pool.Instance)
	}
	for i, d := range p.Spec.Databases {
		tagged(fmt.Sprintf("spec.databases[%d].instance", i), "base", d.Instance)
	}
	for i, c := range p.Spec.Certificates {
		tagged(fmt.Sprintf("spec.certificates[%d].instance", i), "certificat", c.Instance)
	}
	if !p.HasInstances() {
		for i, c := range p.Spec.Crons {
			if c.PerInstance != nil {
				add(fmt.Sprintf("spec.crons[%d].perInstance", i), "sans objet : le projet ne déclare aucune instance")
			}
		}
		for i, s := range p.Spec.Services {
			if s.PerInstance != nil {
				add(fmt.Sprintf("spec.services[%d].perInstance", i), "sans objet : le projet ne déclare aucune instance")
			}
		}
		return
	}

	if p.Spec.App.Kind != model.KindSymfony {
		add("spec.instances", "réservé au type %s : le cache et les journaux de chaque instance passent par "+
			"APP_CACHE_DIR et APP_LOG_DIR, que lit le noyau de Symfony (obtenu %q)", model.KindSymfony, p.Spec.App.Kind)
	}
	if adopted {
		add("spec.instances", "un projet adopté garde ses vhosts, pools et bases réels : il ne se découpe pas en instances")
	}
	if p.IsPrep() {
		add("spec.instances", "une préproduction n'a pas d'instances : elle sert un seul site, sous le wildcard partagé")
	}
	names := map[string]bool{}
	domains := map[string]string{}
	for i, inst := range p.Spec.Instances {
		f := fmt.Sprintf("spec.instances[%d]", i)
		if msg := InstanceNameProblem(inst.Name); msg != "" {
			add(f+".name", "%s", msg)
		}
		if names[inst.Name] {
			add(f+".name", "instance %q déclarée deux fois", inst.Name)
		}
		names[inst.Name] = true
		if len(inst.Domains) == 0 {
			add(f+".domains", "au moins un domaine est requis")
		}
		for _, d := range inst.Domains {
			if _, err := naming.NormalizeHost(d); err != nil {
				add(f+".domains", "%v", err)
				continue
			}
			key := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))
			if other, ok := domains[key]; ok {
				add(f+".domains", "domaine %q déjà servi par l'instance %s", d, other)
			}
			domains[key] = inst.Name
		}
		for _, k := range sortedEnvKeys(inst.Env) {
			switch {
			case !reEnvName.MatchString(k):
				add(f+".env", "nom de variable %q invalide", k)
			case slices.Contains(model.InstanceEnvKeys, k):
				add(f+".env", "%s est posée par ogs pour chaque instance : elle ne se déclare pas", k)
			}
			if strings.ContainsAny(inst.Env[k], "\n\r\x00") {
				add(f+".env", "la valeur de %s tient sur une seule ligne", k)
			}
		}
		count := func(n int, what, remedy string) {
			switch {
			case n == 0:
				add(f, "aucun %s n'est rattaché à l'instance %s — %s", what, inst.Name, remedy)
			case n > 1:
				add(f, "%d %ss sont rattachés à l'instance %s : un seul est admis", n, what, inst.Name)
			}
		}
		pools, vhosts, dbs, certs := 0, 0, 0, 0
		for _, pool := range p.Spec.PHP.Pools {
			if pool.Instance == inst.Name {
				pools++
			}
		}
		for _, vh := range p.Spec.Web.VHosts {
			if vh.Instance == inst.Name {
				vhosts++
				if vh.Pool != inst.Name {
					add(f, "le vhost de l'instance %s doit employer son pool %q, obtenu %q", inst.Name, inst.Name, vh.Pool)
				}
			}
		}
		for _, d := range p.Spec.Databases {
			if d.Instance == inst.Name {
				dbs++
			}
		}
		for _, c := range p.Spec.Certificates {
			if c.Instance == inst.Name {
				certs++
			}
		}
		remedy := "« ogs instance add » pose tout ce qu'une instance demande"
		count(pools, "pool", remedy)
		count(vhosts, "vhost", remedy)
		if dbs > 1 {
			add(f, "%d bases sont rattachées à l'instance %s : une seule est admise", dbs, inst.Name)
		}
		if certs > 1 {
			add(f, "%d certificats sont rattachés à l'instance %s : un seul est admis", certs, inst.Name)
		}
	}
	// Une tâche ou un service dérivés ne doivent pas prendre le nom d'une
	// déclaration commune : « purge-alpha » déclaré à côté de « purge » écrirait
	// la même unité.
	seen := map[string]bool{}
	for _, c := range p.ExpandedCrons() {
		if seen[c.Name] {
			add("spec.crons", "deux tâches tournent sous le nom %q : renommer la tâche déclarée sous ce nom", c.Name)
		}
		seen[c.Name] = true
	}
	seen = map[string]bool{}
	for _, s := range p.ExpandedServices() {
		if seen[s.Name] {
			add("spec.services", "deux services tournent sous le nom %q : renommer le service déclaré sous ce nom", s.Name)
		}
		seen[s.Name] = true
	}
}
