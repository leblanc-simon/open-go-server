// Package unit génère et pilote les services systemd d'un projet.
package unit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"leblanc.io/open-go-server/internal/config"
	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/exec"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/provider/removal"
	"leblanc.io/open-go-server/internal/provider/verify"
	"leblanc.io/open-go-server/internal/template"
)

// Templates connus. Le nom est celui déclaré dans le YAML du projet.
const (
	TemplateMessenger = "symfony-messenger"
	TemplateConsumer  = "rabbitmq-consumer"
	TemplateWorker    = "worker"
)

// Templates énumère les templates de service disponibles.
func Templates() []string {
	return []string{TemplateMessenger, TemplateConsumer, TemplateWorker}
}

// Provider réconcilie les unités systemd d'un projet.
type Provider struct {
	Paths     config.Paths
	Exec      exec.Executor
	Templates *template.Set
	Now       func() time.Time
	// Force autorise l'écrasement d'un fichier qu'ogs n'a pas écrit, après
	// sauvegarde horodatée (§6.4). Sans lui, le refus n'aurait aucune porte de
	// sortie et l'apply du projet resterait bloqué.
	Force bool
}

// Name identifie le provider.
func (p *Provider) Name() string { return "unit" }

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// TargetName renvoie le nom de la cible d'un projet.
func TargetName(id string) string { return "ogs-" + id + ".target" }

// ServiceName renvoie le nom du modèle d'unité d'un service.
func ServiceName(id, service string) string {
	return fmt.Sprintf("ogs-%s-%s@.service", id, service)
}

// InstanceName renvoie le nom d'une instance.
func InstanceName(id, service string, index int) string {
	return fmt.Sprintf("ogs-%s-%s@%d.service", id, service, index)
}

// wantsDir est le répertoire où systemd enregistre les unités activées d'une
// cible. Lire ce répertoire suffit à connaître les instances actives, sans
// interroger systemd — ce qui rend l'observation possible hors ligne.
func (p *Provider) wantsDir(id string) string {
	return filepath.Join(p.Paths.SystemdDir(), TargetName(id)+".wants")
}

// Observed est l'état réel des unités d'un projet.
type Observed struct {
	// Instances associe un service au nombre d'instances activées.
	Instances map[string]int
	// Enabled associe un nom d'instance à sa présence dans la cible.
	Enabled map[string]bool
	// Failed nomme les instances que systemd tient en échec (D121) : le lien
	// d'activation ne dit pas qu'une instance tourne, et une instance morte ou
	// dont le démarrage a échoué passait pour « active » à jamais. Seul l'état
	// « failed » compte : « inactive » est aussi celui d'un service que
	// l'exploitant a arrêté (« service stop », D114), qu'un apply ne relance pas.
	// Vide en mode simulé, et quand systemd ne répond pas — une lecture en échec
	// n'est pas un échec des services (Q-20).
	Failed map[string]bool
}

// Observe lit les unités activées, puis l'état que systemd tient de chacune.
func (p *Provider) Observe(ctx context.Context, proj *model.Project) (Observed, error) {
	obs := Observed{Instances: map[string]int{}, Enabled: map[string]bool{}, Failed: map[string]bool{}}
	entries, err := os.ReadDir(p.wantsDir(proj.ID()))
	if err != nil {
		if os.IsNotExist(err) {
			return obs, nil
		}
		return obs, err
	}
	if states, err := p.states(ctx, proj.ID()); err == nil {
		for unit, state := range states {
			if state == "failed" {
				obs.Failed[unit] = true
			}
		}
	}
	prefix := "ogs-" + proj.ID() + "-"
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".service") {
			continue
		}
		obs.Enabled[name] = true
		// ogs-<id>-<service>@<n>.service
		body := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".service")
		at := strings.LastIndex(body, "@")
		if at < 0 {
			continue
		}
		service := body[:at]
		if n, err := strconv.Atoi(body[at+1:]); err == nil && n > obs.Instances[service] {
			obs.Instances[service] = n
		}
	}
	return obs, nil
}

// unitContext assemble le contexte de rendu d'une unité.
func (p *Provider) unitContext(proj *model.Project, svc model.Service) (map[string]any, error) {
	params := func(key, fallback string) string {
		if svc.Params == nil {
			return fallback
		}
		if v, ok := svc.Params[key]; ok && v != "" {
			return v
		}
		return fallback
	}
	// Un service dérivé d'une instance (D143) garde le transport de sa
	// déclaration : son nom porte en plus celui de l'instance.
	base := strings.TrimSuffix(svc.Name, "-"+svc.Instance)
	transport := params("transport", base)
	envFile := ""
	if svc.Instance != "" {
		envFile = p.Paths.InstanceEnvFile(proj.ID(), svc.Instance)
	}
	interpreter := filepath.Join(model.BinDir(proj.Spec.Layout.Root), "php")
	env := map[string]string{}
	at, err := proj.AppType()
	if err != nil {
		return nil, err
	}
	if at.EnvVar != "" {
		// « prod » en préproduction aussi (D96), comme le pool PHP.
		env[at.EnvVar] = "prod"
	}
	for k, v := range svc.Params {
		if strings.HasPrefix(k, "env.") {
			env[strings.TrimPrefix(k, "env.")] = v
		}
	}
	memory := params("memoryLimit", "128M")
	return map[string]any{
		"Description":    fmt.Sprintf("ogs %s — %s", proj.ID(), svc.Name),
		"Target":         TargetName(proj.ID()),
		"Identifier":     fmt.Sprintf("ogs-%s-%s", proj.ID(), svc.Name),
		"User":           proj.Spec.User.Name,
		"Group":          proj.Spec.User.Group,
		"Workdir":        params("workdir", filepath.Join(proj.Spec.Layout.Root, "www")),
		"Interpreter":    interpreter,
		"Console":        params("console", "bin/console"),
		"Transport":      transport,
		"TimeLimit":      params("timeLimit", "3600"),
		"MemoryLimit":    memory,
		"MemoryLimitMiB": strings.TrimSuffix(strings.TrimSuffix(memory, "M"), "MiB"),
		"Limit":          params("limit", "500"),
		"RestartSec":     params("restartSec", "5"),
		"StopTimeout":    params("stopTimeout", "60"),
		"Command":        params("command", ""),
		"Environment":    env,
		"EnvFile":        envFile,
		"RunDir":         p.Paths.ProjectRunDir(proj.ID()),
		// Un socket Unix est créé en 0777 & ~umask : sans ce réglage il sortirait
		// en 0755, dépourvu du bit d'écriture pour le groupe, et www-data ne
		// pourrait pas s'y connecter (§7.11.3).
		"UMask":       params("umask", "0007"),
		"AfterBroker": proj.Spec.AMQP != nil,
	}, nil
}

// Build calcule le contenu attendu d'une unité de service.
func (p *Provider) Build(proj *model.Project, svc model.Service) ([]byte, error) {
	tmpl := svc.Template
	if tmpl == "" {
		tmpl = TemplateMessenger
	}
	known := false
	for _, t := range Templates() {
		if t == tmpl {
			known = true
		}
	}
	if !known {
		return nil, fmt.Errorf("template de service %q inconnu (connus : %s)",
			tmpl, strings.Join(Templates(), ", "))
	}
	// Messenger n'existe qu'à partir de Symfony 4.1 : proposer ce template sur
	// une 3.4 produirait une unité qui échoue au démarrage.
	if tmpl == TemplateMessenger && proj.Spec.App.Kind == model.KindSymfony &&
		!model.SupportsMessenger(proj.Spec.App.Kind, proj.Spec.App.Version) {
		return nil, fmt.Errorf("le template %s exige Symfony 4.1 ou plus (projet en %s) : "+
			"employer %s", TemplateMessenger, proj.Spec.App.Version, TemplateConsumer)
	}
	ctx, err := p.unitContext(proj, svc)
	if err != nil {
		return nil, err
	}
	if tmpl == TemplateWorker && ctx["Command"] == "" {
		return nil, fmt.Errorf("service %s : le template worker exige un paramètre « command »", svc.Name)
	}
	body, err := p.Templates.Render("systemd/"+tmpl+".service", ctx)
	if err != nil {
		return nil, err
	}
	return fs.Render(fs.Header{
		Project:   proj.ID(),
		Resource:  "unit/" + svc.Name,
		Generated: p.now(),
		Template:  p.Templates.OverridePath("systemd/" + tmpl + ".service"),
	}, body, "#"), nil
}

// buildTarget calcule le contenu de la cible du projet.
func (p *Provider) buildTarget(proj *model.Project) ([]byte, error) {
	body, err := p.Templates.Render("systemd/target", map[string]any{
		"Description": fmt.Sprintf("ogs %s — tous les services", proj.ID()),
	})
	if err != nil {
		return nil, err
	}
	return fs.Render(fs.Header{
		Project:   proj.ID(),
		Resource:  "unit/target",
		Generated: p.now(),
	}, body, "#"), nil
}

// Plan calcule les étapes des unités, de la cible et des instances.
func (p *Provider) Plan(_ context.Context, proj *model.Project, obs Observed) ([]*engine.Step, error) {
	// Une application supervisée est un service comme un autre du point de vue de
	// systemd : son fichier d'unité est écrit par le provider applicatif, mais la
	// cible, l'activation et le démarrage de ses instances relèvent d'ici — sans
	// quoi l'unité existerait sans que rien ne la lance, et l'attente de
	// disponibilité échouerait en accusant l'application.
	appInstances := appServiceInstances(proj)
	if len(proj.ExpandedServices()) == 0 && appInstances == 0 {
		return p.cleanupSteps(proj, obs)
	}
	var steps []*engine.Step
	// Les modèles des services retirés ou renommés partent, après l'arrêt de
	// leurs instances (D100).
	stale, err := p.staleSteps(proj, false)
	if err != nil {
		return nil, err
	}
	steps = append(steps, stale...)

	// 1. La cible, qui permet le pilotage groupé.
	targetPath := filepath.Join(p.Paths.SystemdDir(), TargetName(proj.ID()))
	targetContent, err := p.buildTarget(proj)
	if err != nil {
		return nil, err
	}
	s, err := p.fileStepFor(proj.ID(), "unit/target/"+proj.ID(), targetPath, targetContent,
		"cible "+TargetName(proj.ID()))
	if err != nil {
		return nil, err
	}
	if s != nil {
		steps = append(steps, s)
	}
	steps = append(steps, p.enableTargetStep(proj))

	// 2. Les modèles d'unité.
	wanted := map[string]bool{}
	for _, svc := range proj.ExpandedServices() {
		svc := svc
		content, err := p.Build(proj, svc)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(p.Paths.SystemdDir(), ServiceName(proj.ID(), svc.Name))
		s, err := p.fileStepFor(proj.ID(), "unit/service/"+svc.Name, path, content,
			fmt.Sprintf("unité %s", ServiceName(proj.ID(), svc.Name)))
		if err != nil {
			return nil, err
		}
		if s != nil {
			steps = append(steps, s)
		}

		// 3. Les instances : activer celles qui manquent, désactiver le surplus.
		instances := svc.Instances
		if instances <= 0 {
			instances = 1
		}
		enabled := svc.Enabled == nil || *svc.Enabled
		if !enabled {
			instances = 0
		}
		for i := 1; i <= instances; i++ {
			name := InstanceName(proj.ID(), svc.Name, i)
			wanted[name] = true
			steps = append(steps, p.instanceStep(proj, obs, name))
		}
	}
	for i := 1; i <= appInstances; i++ {
		name := InstanceName(proj.ID(), AppServiceName, i)
		wanted[name] = true
		steps = append(steps, p.instanceStep(proj, obs, name))
	}

	// Le surplus d'instances est désactivé : réduire l'échelle ne doit pas laisser
	// de worker orphelin.
	for name := range obs.Enabled {
		if !wanted[name] {
			steps = append(steps, p.disableStep(proj, name))
		}
	}
	sortSteps(steps)
	return steps, nil
}

// AppServiceName est le nom logique du service d'une application supervisée. Le
// provider applicatif écrit « ogs-<id>-app@.service » ; ce nom fait le lien.
const AppServiceName = "app"

// appServiceInstances renvoie le nombre d'instances de l'application supervisée,
// ou zéro si le projet n'en a pas.
func appServiceInstances(proj *model.Project) int {
	at, err := proj.AppType()
	if err != nil || at.Runtime == "" {
		return 0
	}
	if n := proj.Spec.App.Instances; n > 0 {
		return n
	}
	return 1
}

// cleanupSteps retire les unités d'un projet qui n'en déclare plus : instances
// arrêtées, cible détachée du démarrage, puis modèles et cible retirés (D100).
// Seuls les seconds survivaient : un projet qui retirait son dernier service
// gardait à jamais modèle et cible, que « project delete » ne connaissait pas
// davantage.
func (p *Provider) cleanupSteps(proj *model.Project, obs Observed) ([]*engine.Step, error) {
	var steps []*engine.Step
	for name := range obs.Enabled {
		steps = append(steps, p.disableStep(proj, name))
	}
	if s := p.disableTargetStep(proj); s != nil {
		steps = append(steps, s)
	}
	stale, err := p.staleSteps(proj, true)
	if err != nil {
		return nil, err
	}
	steps = append(steps, stale...)
	sortSteps(steps)
	return steps, nil
}

// StaleFiles énumère les fichiers d'unité qu'ogs a écrits pour un projet, lus
// sur l'en-tête et jamais sur le nom (D76) : modèles de service (« unit/<nom> »),
// cible (« unit/target ») et unité applicative (« app/app »). « project delete »
// y trouve les modèles d'un service retiré avant lui, que la déclaration ne
// nomme plus.
func (p *Provider) StaleFiles(id string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(p.Paths.SystemdDir(), "ogs-*"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, path := range matches {
		if !strings.HasSuffix(path, "@.service") && !strings.HasSuffix(path, ".target") {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		owner, resource, err := fs.ManagedResource(path)
		if err != nil || owner != id {
			continue
		}
		if strings.HasPrefix(resource, "unit/") || resource == "app/app" {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// staleSteps retire, sous les cinq états, les modèles d'unité des services que
// le projet ne déclare plus et, si withTarget, sa cible. L'unité applicative
// relève du provider applicatif, qui libère aussi son port.
func (p *Provider) staleSteps(proj *model.Project, withTarget bool) ([]*engine.Step, error) {
	paths, err := p.StaleFiles(proj.ID())
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, svc := range proj.ExpandedServices() {
		declared[filepath.Join(p.Paths.SystemdDir(), ServiceName(proj.ID(), svc.Name))] = true
	}
	// Le fichier de l'application supervisée n'est jamais un modèle obsolète,
	// même marqué « unit/app » par un service « app » d'avant D121 : le provider
	// applicatif le réécrit sous « app/app » dans le même apply, et le retirer
	// sur la foi de l'en-tête lu au plan emportait l'unité applicative.
	if appServiceInstances(proj) > 0 {
		declared[filepath.Join(p.Paths.SystemdDir(), ServiceName(proj.ID(), AppServiceName))] = true
	}
	targetPath := filepath.Join(p.Paths.SystemdDir(), TargetName(proj.ID()))
	var steps []*engine.Step
	for _, path := range paths {
		_, resource, _ := fs.ManagedResource(path)
		var step removal.File
		switch {
		case resource == "app/app", declared[path]:
			continue
		case path == targetPath:
			if !withTarget {
				continue
			}
			step = removal.File{Resource: "unit/target/" + proj.ID(),
				Summary: "cible obsolète " + TargetName(proj.ID())}
		case resource == "unit/target":
			// Une cible au nom d'un autre projet : son en-tête désigne celui-ci,
			// mais rien ne la lie à ses services. Laissée, comme tout ce qu'on ne
			// sait pas attribuer.
			continue
		default:
			step = removal.File{Resource: "unit/service/" + strings.TrimPrefix(resource, "unit/"),
				Summary: "unité obsolète " + filepath.Base(path)}
		}
		path := path
		step.Path = path
		step.Project = proj.ID()
		step.Force = p.Force
		step.Backups = p.Paths.BackupsDir()
		step.Now = p.now
		step.Reload = []string{"systemd:daemon-reload"}
		step.Links = func() []string { return p.linksTo(proj.ID(), path) }
		// Seuls les fichiers « unit/… » relèvent d'ici ; relu au retrait (D121).
		step.Owns = func(resource string) bool { return strings.HasPrefix(resource, "unit/") }
		s, err := step.Step()
		if err != nil {
			return nil, err
		}
		if s == nil {
			continue
		}
		if path == targetPath && s.Action == engine.Delete {
			// Le répertoire .wants de la cible part avec elle, s'il est vide : ses
			// instances viennent d'être désactivées.
			remove := s.Apply
			s.Apply = func(ctx context.Context) error {
				if err := remove(ctx); err != nil {
					return err
				}
				_ = os.Remove(p.wantsDir(proj.ID()))
				return nil
			}
		}
		steps = append(steps, s)
	}
	return steps, nil
}

// linksTo énumère les liens d'activation qui désignent un fichier d'unité : ils
// partent avec lui, sans quoi systemd garderait une référence à une unité
// introuvable.
func (p *Provider) linksTo(id, path string) []string {
	var out []string
	for _, dir := range []string{p.wantsDir(id), filepath.Join(p.Paths.SystemdDir(), "multi-user.target.wants")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			link := filepath.Join(dir, e.Name())
			if target, err := os.Readlink(link); err == nil && filepath.Clean(target) == path {
				out = append(out, link)
			}
		}
	}
	return out
}

// fileStep produit l'étape d'écriture d'un fichier d'unité, ou rien s'il est
// déjà conforme.
// fileStepFor écrit un fichier d'unité. Le projet est nécessaire pour demander,
// le cas échéant, le redémarrage groupé de ses unités.
func (p *Provider) fileStepFor(project, resource, path string, content []byte, summary string) (*engine.Step, error) {
	state, err := fs.Inspect(path, content)
	// Une unité illisible — chemin occupé par un répertoire, droits ôtés — n'est
	// pas « rien à faire » : confondre les deux faisait annoncer un succès sans
	// que rien n'ait été vérifié ni écrit.
	if err != nil {
		return nil, err
	}
	forced := false
	switch state {
	case fs.StateCurrent:
		return nil, nil
	case fs.StateHandEdited, fs.StateForeign:
		if !p.Force {
			// Une unité éditée à la main porte une intention d'exploitation — une
			// limite mémoire, une variable — que l'écrasement perdrait sans un mot,
			// en redémarrant les services du projet dans la foulée (§6.4). La
			// surcharge supportée par systemd reste le drop-in <unité>.d/.
			return refusStep(resource, summary, path, p.Paths.BackupsDir(), state), nil
		}
		// --force : l'étape redevient une mise à jour ordinaire, annoncée comme
		// telle par « plan » avant qu'« apply » ne l'exécute. La sauvegarde, elle,
		// n'a lieu qu'à l'application : « plan » et « diff » n'écrivent rien.
		forced = true
		state = fs.StateOutdated
		summary += " — écrasement forcé (sauvegarde dans " + p.Paths.BackupsDir() + ")"
	}
	action := engine.Create
	if state != fs.StateAbsent {
		action = engine.Update
	}
	s := engine.NewStep(resource, action, summary)
	s.Diff = func() (string, error) {
		current, err := os.ReadFile(path)
		if err != nil {
			return "nouveau fichier " + path, nil
		}
		return fs.UnifiedDiff(string(current), string(content), path), nil
	}
	var previous []byte
	s.Apply = func(ctx context.Context) error {
		// Une seconde exécution de l'étape ne doit pas reprendre le contenu relu
		// par la première.
		var mode os.FileMode
		previous, mode = verify.ReadPrevious(path)
		if forced {
			// Écraser le travail d'un exploitant sans en garder trace rend
			// l'opération irréversible : la sauvegarde précède l'écriture.
			if _, err := fs.BackupTo(path, p.Paths.BackupsDir(), p.now()); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := fs.EnsureDir(filepath.Dir(path), 0o755, fs.KeepOwner); err != nil {
			return err
		}
		if err := fs.WriteAtomic(path, content, 0o644, fs.KeepOwner); err != nil {
			return err
		}
		// Le moteur ne compense jamais l'étape qui échoue : une unité refusée est
		// rendue ici, sans quoi elle passerait pour conforme au plan suivant (D117).
		return verify.Tolerate(verify.Restore(verify.SystemdUnit(ctx, p.Exec, path), path, previous, mode), previous)
	}
	s.Compensate = func(context.Context) error {
		if previous == nil {
			return os.Remove(path)
		}
		return fs.WriteAtomic(path, previous, 0o644, fs.KeepOwner)
	}
	s.Reload = []string{"systemd:daemon-reload"}
	if action == engine.Update {
		// Relire la définition ne relance rien : un service en cours continue de
		// tourner avec l'ancienne. Sans ce redémarrage, tout changement d'unité —
		// nouvelle commande, nouvelle variable, nouvelle limite — resterait écrit
		// sans jamais prendre effet. La cible les redémarre tous, dans l'ordre.
		s.Reload = append(s.Reload, RestartTargetIntent(project))
	}
	return s, nil
}

// refusStep produit l'étape qui refuse d'écraser un fichier qu'ogs n'a pas
// écrit. Le message nomme la porte de sortie — elle existe désormais — et
// distingue les deux causes : un fichier « non géré » n'a jamais porté la marque
// d'ogs ; un fichier « modifié hors ogs » a été retouché après avoir été généré.
// L'étape ne porte aucune intention de rechargement : rien ne doit être
// redémarré au nom d'une écriture qui n'a pas eu lieu.
func refusStep(resource, summary, path, backups string, state fs.State) *engine.Step {
	libelle, motif := "modifié hors ogs", "a été modifié en dehors d'ogs"
	if state == fs.StateForeign {
		libelle, motif = "non géré par ogs", "existe déjà sans porter la marque d'ogs"
	}
	s := engine.NewStep(resource, engine.Update, summary+" — fichier "+libelle)
	s.Apply = func(context.Context) error {
		return fmt.Errorf("%s %s : relancer avec --force pour l'écraser "+
			"(l'original sera sauvegardé dans %s ; "+
			"la surcharge supportée par systemd est un drop-in %s.d/)",
			path, motif, backups, filepath.Base(path))
	}
	return s
}

// RestartTargetIntent est l'intention de redémarrage groupé des unités d'un
// projet, par sa cible.
func RestartTargetIntent(id string) string { return "systemd:restart-target:" + id }

// enableTargetStep rattache la cible du projet à multi-user.target. Sans ce lien,
// rien ne réclame la cible au démarrage de la machine : les services du projet
// ne repartent pas après un redémarrage, alors que tout paraît en ordre tant que
// la machine reste allumée.
func (p *Provider) enableTargetStep(proj *model.Project) *engine.Step {
	name := TargetName(proj.ID())
	link := filepath.Join(p.Paths.SystemdDir(), "multi-user.target.wants", name)
	if _, err := os.Lstat(link); err == nil {
		return engine.NewStep("unit/target-enable/"+proj.ID(), engine.NoOp,
			fmt.Sprintf("cible %s activée au démarrage", name))
	}
	s := engine.NewStep("unit/target-enable/"+proj.ID(), engine.Create,
		fmt.Sprintf("activation de %s au démarrage", name))
	s.Critical = false
	s.Apply = func(context.Context) error {
		if err := fs.EnsureDir(filepath.Dir(link), 0o755, fs.KeepOwner); err != nil {
			return err
		}
		target := filepath.Join(p.Paths.SystemdDir(), name)
		if err := os.Symlink(target, link); err != nil && !os.IsExist(err) {
			return err
		}
		return nil
	}
	s.Compensate = func(context.Context) error { return os.Remove(link) }
	return s
}

// disableTargetStep détache la cible : un projet sans service, ou supprimé, ne
// doit plus être réclamé au démarrage.
func (p *Provider) disableTargetStep(proj *model.Project) *engine.Step {
	name := TargetName(proj.ID())
	link := filepath.Join(p.Paths.SystemdDir(), "multi-user.target.wants", name)
	if _, err := os.Lstat(link); err != nil {
		return nil
	}
	s := engine.NewStep("unit/target-enable/"+proj.ID(), engine.Delete,
		fmt.Sprintf("désactivation de %s au démarrage", name))
	s.Apply = func(context.Context) error {
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return s
}

// instanceStep juge une instance voulue : à activer si son lien manque, à
// relancer si systemd la tient en échec, conforme sinon.
func (p *Provider) instanceStep(proj *model.Project, obs Observed, name string) *engine.Step {
	switch {
	case !obs.Enabled[name]:
		return p.enableStep(proj, name)
	case obs.Failed[name]:
		return p.relaunchStep(proj, name)
	}
	return engine.NewStep("unit/instance/"+name, engine.NoOp, fmt.Sprintf("instance %s active", name))
}

// relaunchStep relance une instance activée que systemd tient en échec (D121) :
// morte au-delà de StartLimitBurst, ou dont le démarrage a échoué. Le compteur
// d'échecs est acquitté d'abord, sans quoi systemd refuserait le démarrage. Non
// critique comme l'activation : un worker qui retombe ne doit pas défaire le
// déploiement du site. Il retombera en échec, et le plan suivant le relancera
// encore — c'est l'écart réel, et il reste visible à chaque plan au lieu de
// passer pour « actif ».
func (p *Provider) relaunchStep(proj *model.Project, name string) *engine.Step {
	s := engine.NewStep("unit/instance/"+name, engine.Update,
		fmt.Sprintf("relance de %s, en échec", name))
	s.Critical = false
	// Une unité réécrite dans le même apply doit être relue avant la relance.
	s.FlushReloads = true
	s.Apply = func(ctx context.Context) error {
		if err := p.systemctl(ctx, "reset-failed", name); err != nil {
			return err
		}
		return p.startInstances(ctx, proj.ID(), name)
	}
	return s
}

// startInstances démarre des instances, puis la cible du projet sans ses
// dépendances (--job-mode=ignore-requirements). La cible démarre avec ses
// instances (D114) — inactive, elle ne propage ni l'arrêt ni le redémarrage —,
// mais démarrée ordinairement elle tire chacun de ses Wants= : activer une
// instance neuve relançait un worker que l'exploitant avait arrêté (D121).
func (p *Provider) startInstances(ctx context.Context, id string, names ...string) error {
	if err := p.systemctl(ctx, append([]string{"start"}, names...)...); err != nil {
		return err
	}
	return p.systemctl(ctx, "start", "--job-mode=ignore-requirements", TargetName(id))
}

// enableStep active une instance : le lien dans le répertoire .wants de la cible
// est exactement ce que crée « systemctl enable ».
func (p *Provider) enableStep(proj *model.Project, name string) *engine.Step {
	s := engine.NewStep("unit/instance/"+name, engine.Create,
		fmt.Sprintf("activation et démarrage de %s", name))
	link := filepath.Join(p.wantsDir(proj.ID()), name)
	// Non critique : un service qui refuse de démarrer ne doit pas annuler le
	// déploiement du site.
	s.Critical = false
	// Le gestionnaire doit avoir relu ses unités avant qu'on démarre une instance :
	// autrement systemd répond « Unit not found » sur une unité qu'ogs vient
	// pourtant d'écrire. Le daemon-reload est groupé, il est donc vidé ici.
	s.FlushReloads = true
	s.Apply = func(ctx context.Context) error {
		// Le démarrage précède le lien (D121) : le lien posé d'abord, une
		// interruption avant le démarrage laissait une instance « activée » que
		// rien ne lançait, et que le plan tenait pour conforme à jamais. La cible
		// démarre avec l'instance (D114) : laissée inactive, elle ne propageait ni
		// l'arrêt ni le redémarrage — « project delete » arrêtait une cible déjà
		// arrêtée, et userdel échouait sur le worker resté vivant.
		started := p.startInstances(ctx, proj.ID(), name)
		if started != nil && ctx.Err() != nil {
			// Interrompu : rien n'est activé, le plan suivant rejoue l'étape.
			return started
		}
		// Un démarrage refusé laisse l'instance activée : systemd la tient en
		// échec, et le plan suivant la relance (relaunchStep).
		if err := fs.EnsureDir(filepath.Dir(link), 0o755, fs.KeepOwner); err != nil {
			return errors.Join(started, err)
		}
		target := filepath.Join(p.Paths.SystemdDir(), templateOf(name))
		if err := os.Symlink(target, link); err != nil && !os.IsExist(err) {
			return errors.Join(started, err)
		}
		return started
	}
	s.Compensate = func(ctx context.Context) error {
		_ = p.systemctl(ctx, "stop", name)
		return os.Remove(link)
	}
	// Le lien vient d'être créé : sans un nouveau rechargement, la cible ne le
	// connaît pas et n'entraînerait pas l'instance au démarrage de la machine.
	s.Reload = []string{"systemd:daemon-reload"}
	return s
}

// disableStep désactive une instance devenue inutile.
func (p *Provider) disableStep(proj *model.Project, name string) *engine.Step {
	s := engine.NewStep("unit/instance/"+name, engine.Delete,
		fmt.Sprintf("arrêt et désactivation de %s", name))
	link := filepath.Join(p.wantsDir(proj.ID()), name)
	s.Apply = func(ctx context.Context) error {
		if err := p.systemctl(ctx, "stop", name); err != nil {
			return err
		}
		// Un worker qui rend un code non nul sur SIGTERM sort de l'arrêt
		// « failed », et systemd garde l'unité désactivée — son modèle parti,
		// « not-found failed » — à jamais dans list-units (D121).
		_ = p.systemctl(ctx, "reset-failed", name)
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return s
}

// templateOf retrouve le modèle d'une instance : ogs-x-y@3.service → ogs-x-y@.service.
func templateOf(instance string) string {
	at := strings.LastIndex(instance, "@")
	if at < 0 {
		return instance
	}
	return instance[:at+1] + ".service"
}

// systemctl pilote systemd. En mode simulé, rien n'est exécuté : les liens
// d'activation suffisent à rendre l'état observable.
func (p *Provider) systemctl(ctx context.Context, args ...string) error {
	if p.Exec == nil || p.Exec.Simulated() {
		return nil
	}
	_, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: args})
	return err
}

// Control applique un verbe à tous les services d'un projet.
func (p *Provider) Control(ctx context.Context, proj *model.Project, verb string) error {
	return p.ControlID(ctx, proj.ID(), verb)
}

// ControlID applique un verbe à la cible d'un projet ET à chacune de ses
// instances, nommées (D114). La cible seule ne suffit pas : PartOf ne propage
// l'arrêt et le redémarrage que depuis une cible active, et une cible jamais
// démarrée — les instances l'étaient une à une — laissait tourner ses workers
// sous « stop », et les gardait sur leur ancienne définition sous « restart ».
// L'arrêt vise en outre toute unité du projet que systemd tient encore active,
// déclarée ou non : une instance retirée de .wants à la main, une unité dont le
// fichier est parti (« not-found active running »).
func (p *Provider) ControlID(ctx context.Context, id, verb string) error {
	switch verb {
	case "status":
		return p.systemctl(ctx, verb, TargetName(id))
	case "start", "restart":
		units := p.Units(id)
		// Un worker en échec refuse de démarrer passé StartLimitBurst : le
		// compteur est acquitté d'abord (D121). Sans objet pour une unité non
		// chargée, d'où une erreur ignorée.
		_ = p.systemctl(ctx, append([]string{"reset-failed"}, units...)...)
		return p.systemctl(ctx, append([]string{verb}, units...)...)
	case "stop":
		_, err := p.Stop(ctx, id)
		return err
	default:
		return fmt.Errorf("verbe %q inconnu (start, stop, restart ou status)", verb)
	}
}

// Units énumère les unités d'un projet : sa cible, puis les instances activées
// dans son répertoire .wants, dans l'ordre du nom.
func (p *Provider) Units(id string) []string {
	units := []string{TargetName(id)}
	entries, err := os.ReadDir(p.wantsDir(id))
	if err != nil {
		return units
	}
	for _, e := range entries {
		if belongs(e.Name(), id) {
			units = append(units, e.Name())
		}
	}
	return units
}

// InstancePattern est le motif des instances d'un projet : toute unité qu'ogs
// fait tourner pour lui est l'instance d'un modèle ogs-<id>-<nom>@.service —
// services déclarés comme application supervisée. L'identifiant ne contient pas
// de tiret (naming), et le « @ » écarte les unités de parc d'ogs : sans lui, le
// motif d'un projet « ufw » retenait ogs-ufw-rollback.timer, le retour
// automatique du pare-feu (D72, D86), et celui d'un projet « restauration » les
// unités transitoires de db/dump.go.
func InstancePattern(id string) string { return "ogs-" + id + "-*@*.service" }

// Running énumère les unités du projet que systemd tient actives — ou en cours
// d'activation, de rechargement ou d'arrêt : un worker en redémarrage
// automatique est « activating » —, sans se fier à l'état de la cible : sa
// cible, et toute instance de ses modèles (InstancePattern), déclarée ou non.
// En mode simulé, la cible et ses instances sont réputées actives : c'est ce qui
// laisse aux essais l'arrêt et la relance à observer.
func (p *Provider) Running(ctx context.Context, id string) ([]string, error) {
	if p.Exec == nil || p.Exec.Simulated() {
		return p.Units(id), nil
	}
	states, err := p.states(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []string
	for unit, state := range states {
		switch state {
		case "inactive", "failed":
			continue
		}
		out = append(out, unit)
	}
	sort.Strings(out)
	return out, nil
}

// states rend l'état ACTIVE que systemd tient de la cible du projet et de chaque
// instance de ses modèles (InstancePattern). Rien en mode simulé.
func (p *Provider) states(ctx context.Context, id string) (map[string]string, error) {
	out := map[string]string{}
	if p.Exec == nil || p.Exec.Simulated() {
		return out, nil
	}
	res, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: []string{
		"list-units", "--all", "--plain", "--no-legend", "--no-pager", "--full",
		"--", TargetName(id), InstancePattern(id),
	}})
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		fields := strings.Fields(line)
		// Une unité en échec est précédée d'une puce, même sous --plain.
		if len(fields) > 0 && !strings.HasPrefix(fields[0], "ogs-") {
			fields = fields[1:]
		}
		// UNIT LOAD ACTIVE SUB DESCRIPTION
		if len(fields) < 3 || (fields[0] != TargetName(id) && !belongs(fields[0], id)) {
			continue
		}
		out[fields[0]] = fields[2]
	}
	return out, nil
}

// belongs dit si une unité est une instance d'un modèle du projet.
func belongs(unit, id string) bool {
	ok, _ := filepath.Match(InstancePattern(id), unit)
	return ok
}

// Stop arrête toutes les unités actives du projet (Running) d'une seule
// commande, et les rend : ce sont elles qu'un abandon relance (Start), et elles
// seules — un worker que l'exploitant avait arrêté le reste.
func (p *Provider) Stop(ctx context.Context, id string) ([]string, error) {
	running, err := p.Running(ctx, id)
	if err != nil || len(running) == 0 {
		return nil, err
	}
	if err := p.systemctl(ctx, append([]string{"stop"}, running...)...); err != nil {
		return running, err
	}
	// Un worker qui rend un code non nul sur SIGTERM — trap « exit 1 », une
	// JVM — sort de l'arrêt « failed », et l'apply suivant le relançait comme
	// un service tombé (D121). L'arrêt voulu est acquitté : l'unité redevient
	// « inactive », l'état que l'apply respecte.
	_ = p.systemctl(ctx, append([]string{"reset-failed"}, running...)...)
	return running, nil
}

// BrokerTemplate dit si un template de service consomme un broker : Messenger
// (Symfony 4.1 et plus, et tout projet hors Symfony) ou rabbitmq:consumer
// (Symfony avant 4.1, D128). Un template vide vaut Messenger, comme au rendu.
func BrokerTemplate(tmpl string) bool {
	return tmpl == "" || tmpl == TemplateMessenger || tmpl == TemplateConsumer
}

// BrokerServices nomme les services déclarés du projet qui consomment un broker
// (BrokerTemplate), dans l'ordre de la déclaration. Le template worker en est
// exclu : sa commande est libre, et rien ne dit qu'elle lit une file.
func BrokerServices(proj *model.Project) []string {
	var out []string
	for _, s := range proj.ExpandedServices() {
		if BrokerTemplate(s.Template) {
			out = append(out, s.Name)
		}
	}
	return out
}

// ofServices dit si une unité est une instance de l'un des services nommés du
// projet. Le « @ » sépare le nom du service du numéro : « a » ne retient pas
// les instances de « a-b ».
func ofServices(unit, id string, services []string) bool {
	for _, s := range services {
		if strings.HasPrefix(unit, "ogs-"+id+"-"+s+"@") && strings.HasSuffix(unit, ".service") {
			return true
		}
	}
	return false
}

// RunningServices énumère, parmi les unités actives du projet (Running), les
// instances des services nommés. La cible n'en fait jamais partie.
func (p *Provider) RunningServices(ctx context.Context, id string, services []string) ([]string, error) {
	running, err := p.Running(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range running {
		if ofServices(u, id, services) {
			out = append(out, u)
		}
	}
	return out, nil
}

// StopServices arrête les instances actives des services nommés, et elles
// seules : la cible et les autres services du projet — application supervisée
// comprise — continuent de tourner. Comme Stop, l'arrêt est acquitté
// (reset-failed) : l'unité redevient « inactive », l'état que l'apply respecte
// (D121), et un worker qui rend 1 sur SIGTERM n'est pas relancé par lui.
func (p *Provider) StopServices(ctx context.Context, id string, services []string) ([]string, error) {
	running, err := p.RunningServices(ctx, id, services)
	if err != nil || len(running) == 0 {
		return nil, err
	}
	if err := p.systemctl(ctx, append([]string{"stop"}, running...)...); err != nil {
		return running, err
	}
	_ = p.systemctl(ctx, append([]string{"reset-failed"}, running...)...)
	return running, nil
}

// EnabledServices énumère les instances activées (.wants) des services nommés.
func (p *Provider) EnabledServices(id string, services []string) []string {
	var out []string
	for _, u := range p.Units(id) {
		if ofServices(u, id, services) {
			out = append(out, u)
		}
	}
	return out
}

// StartServices démarre les instances activées des services nommés, puis la
// cible sans ses dépendances (startInstances) : une instance démarrée hors de
// sa cible ne s'arrêterait plus avec elle (D114), et la cible démarrée
// ordinairement relancerait les autres services que l'exploitant a arrêtés.
// Le compteur d'échecs est acquitté d'abord, comme pour « service start ».
func (p *Provider) StartServices(ctx context.Context, id string, services []string) ([]string, error) {
	units := p.EnabledServices(id, services)
	if len(units) == 0 {
		return nil, nil
	}
	_ = p.systemctl(ctx, append([]string{"reset-failed"}, units...)...)
	return units, p.startInstances(ctx, id, units...)
}

// Start relance les unités d'un projet qu'un Stop a rendues, et elles seules.
// Les instances sont démarrées par leur nom ; la cible, si elle tournait, sans
// ses dépendances (--job-mode=ignore-requirements) : démarrée ordinairement,
// elle tire chacun de ses Wants= et relançait un worker que l'exploitant avait
// arrêté (D114).
func (p *Provider) Start(ctx context.Context, id string, units []string) error {
	var instances []string
	target := false
	for _, u := range units {
		if u == TargetName(id) {
			target = true
		} else {
			instances = append(instances, u)
		}
	}
	var errs []error
	if len(instances) > 0 {
		errs = append(errs, p.systemctl(ctx, append([]string{"start"}, instances...)...))
	}
	if target {
		errs = append(errs, p.systemctl(ctx, "start", "--job-mode=ignore-requirements", TargetName(id)))
	}
	return errors.Join(errs...)
}

// Scale ajuste le nombre d'instances d'un service en base, sans passer par le
// fichier de projet : c'est une opération d'exploitation, pas une déclaration.
func (p *Provider) Scale(ctx context.Context, proj *model.Project, service string, count int) ([]string, error) {
	if count < 0 {
		return nil, fmt.Errorf("nombre d'instances négatif")
	}
	obs, err := p.Observe(ctx, proj)
	if err != nil {
		return nil, err
	}
	current := obs.Instances[service]
	var changed []string
	for i := current + 1; i <= count; i++ {
		name := InstanceName(proj.ID(), service, i)
		link := filepath.Join(p.wantsDir(proj.ID()), name)
		if err := fs.EnsureDir(filepath.Dir(link), 0o755, fs.KeepOwner); err != nil {
			return changed, err
		}
		target := filepath.Join(p.Paths.SystemdDir(), ServiceName(proj.ID(), service))
		if err := os.Symlink(target, link); err != nil && !os.IsExist(err) {
			return changed, err
		}
		if err := p.startInstances(ctx, proj.ID(), name); err != nil {
			return changed, err
		}
		changed = append(changed, "+"+name)
	}
	for i := current; i > count; i-- {
		name := InstanceName(proj.ID(), service, i)
		if err := p.systemctl(ctx, "stop", name); err != nil {
			return changed, err
		}
		if err := os.Remove(filepath.Join(p.wantsDir(proj.ID()), name)); err != nil && !os.IsNotExist(err) {
			return changed, err
		}
		changed = append(changed, "-"+name)
	}
	return changed, nil
}

// Logs écrit dans out les journaux des instances d'un service du projet, au fil
// de l'eau — sans fin sous follow, jusqu'à l'annulation du contexte. La sortie
// était capturée puis jetée : « service logs » n'affichait rien, et « -f »
// accumulait le flux en mémoire (Q-66). journalctl ne lance jamais de pager : il
// tourne dans son propre groupe de processus, hors du premier plan du terminal,
// où un pager resterait arrêté sur sa première lecture.
//
// Le nom ne peut porter ni joker ni « @ » : le motif viserait alors les unités
// d'autres services, voire d'autres projets. L'appelant vérifie en outre qu'il
// désigne un service du projet.
func (p *Provider) Logs(ctx context.Context, proj *model.Project, service string, follow bool, lines int,
	out, errOut io.Writer) error {
	if service == "" || strings.HasPrefix(service, "-") || strings.ContainsAny(service, "*?[]\\@/ ") {
		return fmt.Errorf("nom de service invalide : %q", service)
	}
	pattern := fmt.Sprintf("ogs-%s-%s@*", proj.ID(), service)
	args := []string{"-u", pattern, "-n", strconv.Itoa(lines), "--no-pager"}
	if follow {
		args = append(args, "-f")
	}
	_, err := p.Exec.Run(ctx, exec.Command{Name: "journalctl", Args: args, Stdout: out, Stderr: errOut})
	return err
}

// sortSteps rend l'ordre des étapes déterministe : sans cela, l'itération sur une
// table produirait un plan différent à chaque appel.
// sortSteps ordonne les étapes selon le cycle de vie, non par nom : une instance
// ne peut pas démarrer avant que son modèle d'unité existe, et un fichier
// d'unité ne peut pas être retiré avant que ses instances soient arrêtées. Le
// nom ne sert qu'à départager, pour que le plan reste reproductible.
func sortSteps(steps []*engine.Step) {
	rang := func(s *engine.Step) int {
		suppression := s.Action == engine.Delete
		switch {
		case strings.HasPrefix(s.Resource, "unit/target-enable/"):
			if suppression {
				return 5
			}
			return 1 // après l'écriture de la cible, avant les instances
		case strings.HasPrefix(s.Resource, "unit/target/"):
			if suppression {
				return 5 // la cible part en dernier
			}
			return 0 // et arrive en premier
		case strings.HasPrefix(s.Resource, "unit/service/"):
			if suppression {
				return 4
			}
			return 1
		default: // unit/instance/
			if suppression {
				return 3 // arrêter avant de retirer les fichiers
			}
			return 2 // démarrer après les avoir écrits
		}
	}
	sort.SliceStable(steps, func(i, j int) bool {
		if ri, rj := rang(steps[i]), rang(steps[j]); ri != rj {
			return ri < rj
		}
		return steps[i].Resource < steps[j].Resource
	})
}
