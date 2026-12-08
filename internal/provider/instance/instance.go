// Package instance écrit les variables des instances d'un projet multi-instances
// (D143) : un fichier pour systemd, lu par les tâches et les services de
// l'instance (EnvironmentFile=), un autre pour FPM, que le pool de l'instance
// inclut.
//
// Ces variables portent des secrets — la DATABASE_URL et le
// MESSENGER_TRANSPORT_DSN de l'instance, mots de passe compris. Un vhost, un
// pool ou une unité s'écrivent en 0644, lisibles par tous les comptes de la
// machine : aucun d'eux ne peut les porter. Les deux fichiers vivent donc sous
// /etc/ogs/env, en 0600 root:root, le régime de D75 et d'« ogs harden » : le
// maître FPM et systemd les lisent en root, avant tout changement d'identité.
package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"leblanc.io/open-go-server/internal/config"
	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/provider/removal"
	"leblanc.io/open-go-server/internal/template"
)

// Mode des deux fichiers : ils portent des mots de passe.
const fileMode os.FileMode = 0o600

// Préfixes des ressources que portent les en-têtes.
const (
	resourceEnv = "instance/env/"
	resourceFPM = "instance/fpm/"
)

// Secrets rend les variables secrètes d'une instance — DATABASE_URL,
// MESSENGER_TRANSPORT_DSN —, et nomme celles qui manquent : un mot de passe pas
// encore scellé (premier apply), un moteur injoignable.
type Secrets func(ctx context.Context, proj *model.Project, instance string) (vars map[string]string, missing []string)

// Provider écrit les fichiers de variables des instances.
type Provider struct {
	Paths   config.Paths
	Secrets Secrets
	// Force reprend un fichier retouché, après sauvegarde (§6.4).
	Force bool
	Now   func() time.Time
}

// Name identifie le provider.
func (p *Provider) Name() string { return "instance" }

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Env rend les variables d'une instance : celles qu'elle déclare, puis celles
// d'ogs, qui l'emportent. missing nomme les secrets indisponibles.
func (p *Provider) Env(ctx context.Context, proj *model.Project, inst model.Instance) (map[string]string, []string) {
	vars := map[string]string{}
	for k, v := range inst.Env {
		vars[k] = v
	}
	dir := proj.InstanceAppDir(inst.Name)
	vars[model.InstanceVar] = inst.Name
	vars[model.CacheDirVar] = filepath.Join(dir, "cache")
	vars[model.LogDirVar] = filepath.Join(dir, "log")
	var missing []string
	if p.Secrets != nil {
		secrets, m := p.Secrets(ctx, proj, inst.Name)
		for k, v := range secrets {
			vars[k] = v
		}
		missing = m
	}
	return vars, missing
}

// Contents rend le corps des deux fichiers d'une instance, en-têtes compris.
func (p *Provider) Contents(proj *model.Project, inst model.Instance, vars map[string]string) (env, fpm []byte) {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var e, f strings.Builder
	fmt.Fprintf(&e, "# Variables de l'instance %s du projet %s (D143), lues par systemd.\n", inst.Name, proj.ID())
	fmt.Fprintf(&f, "; Variables de l'instance %s du projet %s (D143), incluses par son pool.\n", inst.Name, proj.ID())
	for _, k := range keys {
		fmt.Fprintf(&e, "%s=%s\n", k, EnvFileValue(vars[k]))
		fmt.Fprintf(&f, "env[%s] = %s\n", k, template.FPMValue("env", vars[k]))
	}
	now := p.now()
	env = fs.Render(fs.Header{Project: proj.ID(), Resource: resourceEnv + inst.Name, Generated: now},
		[]byte(e.String()), "#")
	fpm = fs.Render(fs.Header{Project: proj.ID(), Resource: resourceFPM + inst.Name, Generated: now},
		[]byte(f.String()), ";")
	return env, fpm
}

// EnvFileValue cite une valeur pour un fichier d'EnvironmentFile=. Une valeur
// simple reste nue ; toute autre passe entre apostrophes, où systemd ne
// développe rien, et une valeur qui en porte une entre guillemets, la barre
// oblique, le guillemet, le dollar et l'accent grave échappés.
func EnvFileValue(v string) string {
	simple := v != ""
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_-./:@+,=%?&", r)) {
			simple = false
			break
		}
	}
	switch {
	case simple:
		return v
	case !strings.Contains(v, "'"):
		return "'" + v + "'"
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")
	return `"` + r.Replace(v) + `"`
}

// Plan calcule une étape par instance : les deux fichiers s'écrivent ensemble.
// Elle vient après les bases et le broker, dont elle relit les mots de passe,
// et avant les pools qui incluent le fichier de FPM.
func (p *Provider) Plan(ctx context.Context, proj *model.Project) ([]*engine.Step, error) {
	var steps []*engine.Step
	for _, inst := range proj.Spec.Instances {
		s, err := p.step(ctx, proj, inst)
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	return steps, nil
}

func (p *Provider) step(ctx context.Context, proj *model.Project, inst model.Instance) (*engine.Step, error) {
	envPath := p.Paths.InstanceEnvFile(proj.ID(), inst.Name)
	fpmPath := p.Paths.InstanceFPMFile(proj.ID(), inst.Name)
	for _, path := range []string{envPath, fpmPath} {
		if err := fs.CheckOwner(path, proj.ID(), "variables de l'instance "+inst.Name); err != nil {
			return nil, err
		}
	}
	vars, missing := p.Env(ctx, proj, inst)
	env, fpm := p.Contents(proj, inst, vars)
	envState, err := fs.Inspect(envPath, env)
	if err != nil {
		return nil, err
	}
	fpmState, err := fs.Inspect(fpmPath, fpm)
	if err != nil {
		return nil, err
	}
	resource := resourceEnv + inst.Name
	summary := fmt.Sprintf("variables de l'instance %s (%s, %s)", inst.Name, envPath, filepath.Base(fpmPath))
	state := worst(envState, fpmState)
	forced := false
	if (state == fs.StateHandEdited || state == fs.StateForeign) && p.Force {
		state, forced = fs.StateOutdated, true
		summary += " — écrasement forcé (sauvegarde dans " + p.Paths.BackupsDir() + ")"
	}
	switch state {
	case fs.StateCurrent:
		if len(missing) == 0 {
			return engine.NewStep(resource, engine.NoOp, summary), nil
		}
	case fs.StateHandEdited, fs.StateForeign:
		s := engine.NewStep(resource, engine.Update, summary+" — "+describeRefusal(state))
		s.Critical = false
		reason := fmt.Errorf("%s ou %s n'est pas tel qu'ogs l'a écrit : « ogs apply %s --force » le "+
			"réécrit après sauvegarde", envPath, fpmPath, proj.ID())
		s.Apply = func(context.Context) error { return reason }
		return s, nil
	}
	action := engine.Update
	if envState == fs.StateAbsent && fpmState == fs.StateAbsent {
		action = engine.Create
	}
	if len(missing) > 0 {
		summary += " — secrets relus à l'application"
	}
	s := engine.NewStep(resource, action, summary)
	// Une variable manquante ne déroule pas le site : le reste de l'instance est
	// servi, et l'apply suivant complète le fichier (code 6).
	s.Critical = false
	// Le diff ne montre que les noms : les valeurs portent des mots de passe.
	s.Diff = func() (string, error) { return maskedDiff(envPath, vars), nil }
	var prevEnv, prevFPM []byte
	var hadEnv, hadFPM bool
	s.Apply = func(ctx context.Context) error {
		// Les secrets sont relus à l'application : la base et le broker de
		// l'instance viennent d'être créés, mots de passe scellés.
		vars, missing := p.Env(ctx, proj, inst)
		env, fpm := p.Contents(proj, inst, vars)
		if err := fs.EnsureSharedDir(p.Paths.EnvFilesDir(), 0o700); err != nil {
			return err
		}
		if data, err := os.ReadFile(envPath); err == nil {
			prevEnv, hadEnv = data, true
		}
		if data, err := os.ReadFile(fpmPath); err == nil {
			prevFPM, hadFPM = data, true
		}
		if forced {
			for _, path := range []string{envPath, fpmPath} {
				if _, err := fs.BackupTo(path, p.Paths.BackupsDir(), p.now()); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		if err := fs.WriteAtomic(envPath, env, fileMode, fs.KeepOwner); err != nil {
			return err
		}
		if err := fs.WriteAtomic(fpmPath, fpm, fileMode, fs.KeepOwner); err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("instance %s : %s indisponible(s) — le fichier est écrit sans, et « ogs apply %s » "+
				"le complétera", inst.Name, strings.Join(missing, ", "), proj.ID())
		}
		return nil
	}
	s.Compensate = func(context.Context) error {
		return errors.Join(restore(envPath, prevEnv, hadEnv), restore(fpmPath, prevFPM, hadFPM))
	}
	// FPM relit le fichier inclus à son rechargement ; les services de l'instance
	// ne relisent le leur qu'à leur redémarrage. Les tâches le relisent à chaque
	// exécution.
	if pool, ok := proj.InstancePool(inst.Name); ok {
		s.Reload = append(s.Reload, "php:"+pool.Version)
	}
	if len(proj.ExpandedServices()) > 0 && action == engine.Update {
		s.Reload = append(s.Reload, "systemd:restart-target:"+proj.ID())
	}
	return s, nil
}

func restore(path string, data []byte, had bool) error {
	if had {
		return fs.WriteAtomic(path, data, fileMode, fs.KeepOwner)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// worst rend l'état qui décide de l'étape : un refus l'emporte sur une écriture,
// une écriture sur la conformité.
func worst(a, b fs.State) fs.State {
	rank := func(s fs.State) int {
		switch s {
		case fs.StateForeign:
			return 4
		case fs.StateHandEdited:
			return 3
		case fs.StateOutdated, fs.StateAbsent:
			return 2
		}
		return 1
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

func describeRefusal(state fs.State) string {
	if state == fs.StateForeign {
		return "refusé : fichier non géré par ogs"
	}
	return "refusé : modifié à la main (--force pour l'écraser)"
}

// maskedDiff décrit le changement par les seuls noms de variables : la valeur
// d'une DATABASE_URL porte un mot de passe, et « ogs diff » s'affiche, se
// colle dans un ticket et se journalise.
func maskedDiff(path string, vars map[string]string) string {
	current := map[string]string{}
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok {
				current[k] = v
			}
		}
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	for k := range current {
		if _, ok := vars[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		want, wanted := vars[k]
		have, had := current[k]
		switch {
		case !had:
			fmt.Fprintf(&b, "+ %s (valeur masquée)\n", k)
		case !wanted:
			fmt.Fprintf(&b, "- %s\n", k)
		case EnvFileValue(want) != have:
			fmt.Fprintf(&b, "~ %s (valeur masquée)\n", k)
		}
	}
	return b.String()
}

// OwnedFiles énumère les fichiers de variables que l'en-tête attribue au
// projet, déclarés ou non.
func (p *Provider) OwnedFiles(id string) []string {
	entries, err := os.ReadDir(p.Paths.EnvFilesDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, id+".") || e.IsDir() {
			continue
		}
		path := filepath.Join(p.Paths.EnvFilesDir(), name)
		owner, resource, err := fs.ManagedResource(path)
		if err != nil || owner != id {
			continue
		}
		if strings.HasPrefix(resource, resourceEnv) || strings.HasPrefix(resource, resourceFPM) {
			out = append(out, path)
		}
	}
	return out
}

// Files énumère les fichiers des instances déclarées puis ceux que l'en-tête
// attribue au projet : ce que sa suppression retire.
func (p *Provider) Files(proj *model.Project) []string {
	var out []string
	for _, inst := range proj.Spec.Instances {
		out = append(out, p.Paths.InstanceEnvFile(proj.ID(), inst.Name), p.Paths.InstanceFPMFile(proj.ID(), inst.Name))
	}
	for _, path := range p.OwnedFiles(proj.ID()) {
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// PlanStale retire les fichiers d'une instance que la déclaration ne porte
// plus. Il vient après les pools et les unités, qui ne les désignent plus.
func (p *Provider) PlanStale(proj *model.Project) ([]*engine.Step, error) {
	declared := map[string]bool{}
	for _, inst := range proj.Spec.Instances {
		declared[p.Paths.InstanceEnvFile(proj.ID(), inst.Name)] = true
		declared[p.Paths.InstanceFPMFile(proj.ID(), inst.Name)] = true
	}
	var steps []*engine.Step
	for _, path := range p.OwnedFiles(proj.ID()) {
		if declared[path] {
			continue
		}
		s, err := removal.File{
			Resource: "instance/stale/" + filepath.Base(path),
			Summary:  "variables d'une instance retirée : " + path,
			Path:     path, Project: proj.ID(),
			Force: p.Force, Backups: p.Paths.BackupsDir(), Now: p.Now,
		}.Step()
		if err != nil {
			return nil, err
		}
		if s != nil {
			steps = append(steps, s)
		}
	}
	return steps, nil
}
