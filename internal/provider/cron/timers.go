package cron

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"leblanc.io/open-go-server/internal/config"
	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/exec"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/provider/removal"
	"leblanc.io/open-go-server/internal/provider/verify"
)

// Ce fichier porte la forme que D140 donne aux tâches planifiées : une paire
// d'unités systemd par tâche, « ogs-<id>-cron-<nom>.service » et « .timer », à
// la place de la ligne de /etc/cron.d/ogs-<id>.

// UnitBase rend le nom commun aux deux unités d'une tâche, sans suffixe.
func UnitBase(id, name string) string { return "ogs-" + id + "-cron-" + name }

// ServiceUnit rend le nom du service d'une tâche.
func ServiceUnit(id, name string) string { return UnitBase(id, name) + ".service" }

// TimerUnit rend le nom du timer d'une tâche.
func TimerUnit(id, name string) string { return UnitBase(id, name) + ".timer" }

// reNomUnite borne le nom d'une tâche à ce qu'un nom d'unité admet. La
// validation laisse passer « + », « = », « , » ou « @ », que systemd refuse dans
// un nom d'unité — et « @ » ferait de la tâche l'instance d'un modèle, que le
// provider d'unités prendrait pour l'un de ses services (unit.InstancePattern).
// Le refus tombe au plan du projet, jamais au chargement : des déclarations
// portent peut-être déjà un tel nom, valide sous cron.
var reNomUnite = regexp.MustCompile(`^[A-Za-z0-9_:-]+$`)

// UnitNameProblem dit pourquoi le nom d'une tâche ne peut pas nommer ses unités.
func UnitNameProblem(name string) error {
	if !reNomUnite.MatchString(name) {
		return fmt.Errorf("tâche %q : un nom d'unité systemd n'admet que lettres, chiffres, « - », « _ » et « : »", name)
	}
	return nil
}

// timer est une tâche prête à devenir une paire d'unités.
type timer struct {
	job
	Timezone  string
	Calendars []string
	// NoLock est vrai quand la déclaration écarte le verrou : sans effet sous
	// systemd, qui ne relance jamais un service encore actif (D140).
	NoLock bool
}

// timers traduit les déclarations en paires d'unités, et refuse ce que D140
// refuse : un nom qui ne fait pas un nom d'unité, un fuseau inconnu, un horaire
// à l'heure 2 dans un fuseau qui change d'heure. Chaque refus fait échouer le
// plan du projet (code 3), jamais le chargement du parc.
func (p *Provider) timers(proj *model.Project) ([]timer, error) {
	jobs, err := p.jobs(proj)
	if err != nil {
		return nil, err
	}
	fallback := p.Timezone
	if fallback == "" {
		fallback = config.DefaultCronTimezone
	}
	out := make([]timer, 0, len(jobs))
	for i, j := range jobs {
		decl := proj.Spec.Crons[i]
		if err := UnitNameProblem(j.Name); err != nil {
			return nil, err
		}
		tz := Timezone(decl, fallback)
		if err := TimezoneProblem(tz); err != nil {
			if decl.Timezone == "" {
				return nil, fmt.Errorf("tâche %s : cron.timezone de config.yaml : %w", j.Name, err)
			}
			return nil, fmt.Errorf("tâche %s : %w", j.Name, err)
		}
		if err := DSTProblem(j.Schedule, tz); err != nil {
			return nil, fmt.Errorf("tâche %s : %w", j.Name, err)
		}
		calendars, err := OnCalendar(j.Schedule, tz)
		if err != nil {
			return nil, fmt.Errorf("tâche %s : horaire %q : %w", j.Name, j.Schedule, err)
		}
		// systemd lit « append: » jusqu'à la fin de la ligne et y résout les
		// spécificateurs : un blanc ou un « % » y désigneraient un autre fichier.
		if strings.ContainsAny(j.Log, " \t%") {
			return nil, fmt.Errorf("tâche %s : chemin de journal %q inutilisable dans une unité", j.Name, j.Log)
		}
		out = append(out, timer{job: j, Timezone: tz, Calendars: calendars,
			NoLock: decl.Lock != nil && !*decl.Lock})
	}
	return out, nil
}

// buildService calcule le contenu du service d'une tâche.
func (p *Provider) buildService(proj *model.Project, t timer) ([]byte, error) {
	body, err := p.Templates.Render("systemd/cron.service", map[string]any{
		"Description": fmt.Sprintf("ogs %s — tâche %s", proj.ID(), t.Name),
		"User":        proj.Spec.User.Name,
		"Group":       proj.Spec.User.Group,
		"Timezone":    t.Timezone,
		"ExecStart":   ExecStart(t.Command),
		"Log":         t.Log,
	})
	if err != nil {
		return nil, err
	}
	return fs.Render(fs.Header{
		Project:   proj.ID(),
		Resource:  "cron/service/" + t.Name,
		Generated: p.now(),
		Template:  p.Templates.OverridePath("systemd/cron.service"),
	}, body, "#"), nil
}

// buildTimer calcule le contenu du timer d'une tâche.
func (p *Provider) buildTimer(proj *model.Project, t timer) ([]byte, error) {
	body, err := p.Templates.Render("systemd/cron.timer", map[string]any{
		"Description": fmt.Sprintf("ogs %s — horaire de la tâche %s (%s)", proj.ID(), t.Name, t.Schedule),
		"Calendars":   t.Calendars,
	})
	if err != nil {
		return nil, err
	}
	return fs.Render(fs.Header{
		Project:   proj.ID(),
		Resource:  "cron/timer/" + t.Name,
		Generated: p.now(),
		Template:  p.Templates.OverridePath("systemd/cron.timer"),
	}, body, "#"), nil
}

// timersWants est le répertoire où « systemctl enable » lie un timer.
func (p *Provider) timersWants() string {
	return filepath.Join(p.Paths.SystemdDir(), "timers.target.wants")
}

// TimerObserved est l'état réel des timers d'un projet.
type TimerObserved struct {
	// Enabled nomme les timers liés dans timers.target.wants : c'est ce que pose
	// « systemctl enable », et ce qui les fait repartir au démarrage.
	Enabled map[string]bool
	// Active nomme les timers que systemd tient actifs. Il n'a de sens que si
	// Live : sans systemd (conteneur d'essai, mode simulé), rien ne tourne, et
	// un plan qui relancerait tout timer « arrêté » oscillerait (D105).
	Active map[string]bool
	// Failed nomme les services dont la dernière exécution a échoué : « doctor »
	// et « status » le disent, l'apply ne relance jamais une tâche.
	Failed map[string]bool
	Live   bool
}

// systemdBooted dit si systemd est le gestionnaire du système (sd_booted).
var systemdBooted = func() bool {
	info, err := os.Stat("/run/systemd/system")
	return err == nil && info.IsDir()
}

// ObserveTimers lit les timers activés du projet, puis l'état que systemd tient
// de ses unités de tâche. Une lecture de systemd en échec n'est pas un arrêt des
// timers (Q-20) : l'état actif reste alors inobservé.
func (p *Provider) ObserveTimers(ctx context.Context, proj *model.Project) (TimerObserved, error) {
	obs := TimerObserved{Enabled: map[string]bool{}, Active: map[string]bool{}, Failed: map[string]bool{}}
	prefix := "ogs-" + proj.ID() + "-cron-"
	entries, err := os.ReadDir(p.timersWants())
	if err != nil && !os.IsNotExist(err) {
		return obs, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), ".timer") {
			obs.Enabled[e.Name()] = true
		}
	}
	if p.Exec == nil || p.Exec.Simulated() || !systemdBooted() {
		return obs, nil
	}
	res, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: []string{
		"list-units", "--all", "--plain", "--no-legend", "--no-pager", "--full",
		"--", prefix + "*.timer", prefix + "*.service",
	}})
	if err != nil {
		return obs, nil
	}
	obs.Live = true
	for _, line := range strings.Split(res.Stdout, "\n") {
		fields := strings.Fields(line)
		// Une unité en échec est précédée d'une puce, même sous --plain.
		if len(fields) > 0 && !strings.HasPrefix(fields[0], "ogs-") {
			fields = fields[1:]
		}
		// UNIT LOAD ACTIVE SUB DESCRIPTION ; un « @ » désigne l'instance d'un
		// service déclaré nommé « cron-… », jamais une tâche.
		if len(fields) < 3 || !strings.HasPrefix(fields[0], prefix) || strings.Contains(fields[0], "@") {
			continue
		}
		switch {
		case strings.HasSuffix(fields[0], ".timer") && fields[2] == "active":
			obs.Active[fields[0]] = true
		case strings.HasSuffix(fields[0], ".service") && fields[2] == "failed":
			obs.Failed[fields[0]] = true
		}
	}
	return obs, nil
}

// PlanTimers calcule les étapes de la forme systemd des tâches : journaux,
// services et timers, activation observée de chaque timer, retrait de ce que le
// projet ne déclare plus. Il ne touche pas à /etc/cron.d : la bascule de l'une
// à l'autre forme, et la garde qui n'active aucun timer tant que le fichier
// subsiste, relèvent de l'appelant (D140, migration).
func (p *Provider) PlanTimers(ctx context.Context, proj *model.Project, obs TimerObserved) ([]*engine.Step, error) {
	timers, err := p.timers(proj)
	if err != nil {
		return nil, err
	}
	var steps []*engine.Step
	wanted := map[string]bool{}
	jobs := make([]job, 0, len(timers))
	for _, t := range timers {
		jobs = append(jobs, t.job)
	}
	steps = append(steps, p.logSteps(proj, jobs)...)

	for _, t := range timers {
		service, err := p.buildService(proj, t)
		if err != nil {
			return nil, err
		}
		timerContent, err := p.buildTimer(proj, t)
		if err != nil {
			return nil, err
		}
		servicePath := filepath.Join(p.Paths.SystemdDir(), ServiceUnit(proj.ID(), t.Name))
		timerPath := filepath.Join(p.Paths.SystemdDir(), TimerUnit(proj.ID(), t.Name))
		wanted[servicePath], wanted[timerPath] = true, true

		s, err := p.unitFileStep("cron/service/"+t.Name, servicePath, service,
			"unité "+filepath.Base(servicePath))
		if err != nil {
			return nil, err
		}
		if s != nil {
			steps = append(steps, s)
		}
		timerStep, err := p.unitFileStep("cron/timer/"+t.Name, timerPath, timerContent,
			fmt.Sprintf("timer %s (%s)", filepath.Base(timerPath), strings.Join(t.Calendars, " ; ")))
		if err != nil {
			return nil, err
		}
		if timerStep != nil {
			steps = append(steps, timerStep)
		}
		steps = append(steps, p.activationStep(proj, obs, t, timerStep != nil && timerStep.Action == engine.Update))
		if t.NoLock {
			steps = append(steps, engine.NewStep("cron/lock/"+t.Name, engine.NoOp,
				fmt.Sprintf("tâche %s : « lock: false » sans effet — systemd ne relance jamais "+
					"une tâche encore en cours (D140)", t.Name)))
		}
	}
	steps = append(steps, legacySteps(jobs)...)

	stale, err := p.staleTimerSteps(proj, obs, wanted)
	if err != nil {
		return nil, err
	}
	steps = append(steps, stale...)
	sortTimerSteps(steps)
	return steps, nil
}

// logSteps crée les journaux qui manquent : le répertoire des journaux est à
// root (D71), la tâche ne pourrait pas les créer.
func (p *Provider) logSteps(proj *model.Project, jobs []job) []*engine.Step {
	var steps []*engine.Step
	for _, j := range jobs {
		j := j
		if _, err := os.Stat(j.Log); err == nil {
			continue
		}
		s := engine.NewStep("cron/log/"+j.Name, engine.Create,
			fmt.Sprintf("journal de la tâche %s (%s)", j.Name, filepath.Base(j.Log)))
		s.Apply = func(context.Context) error { return p.createLog(proj, j.Log) }
		s.Compensate = func(context.Context) error { return os.Remove(j.Log) }
		steps = append(steps, s)
	}
	return steps
}

// unitFileStep écrit un fichier d'unité de tâche sous les cinq états, ou rien
// s'il est conforme. À la différence des services du projet, une unité de tâche
// réécrite ne redémarre rien : le service est relu à sa prochaine exécution, le
// timer est relancé par son étape d'activation.
func (p *Provider) unitFileStep(resource, path string, content []byte, summary string) (*engine.Step, error) {
	state, err := fs.Inspect(path, content)
	if err != nil {
		return nil, err
	}
	forced := false
	switch state {
	case fs.StateCurrent:
		return nil, nil
	case fs.StateHandEdited, fs.StateForeign:
		if !p.Force {
			return refusStep(resource, summary, path, p.Paths.BackupsDir(), state), nil
		}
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
		var mode os.FileMode
		previous, mode = verify.ReadPrevious(path)
		if forced {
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
		// rendue ici (D117).
		return verify.Tolerate(verify.Restore(verify.SystemdUnit(ctx, p.Exec, path), path, previous, mode), previous)
	}
	s.Compensate = func(context.Context) error {
		if previous == nil {
			return os.Remove(path)
		}
		return fs.WriteAtomic(path, previous, 0o644, fs.KeepOwner)
	}
	s.Reload = []string{"systemd:daemon-reload"}
	return s, nil
}

// activationStep juge le timer d'une tâche (D105). Activée : lié et démarré
// s'il ne l'est pas, relancé s'il est arrêté ou si son horaire vient d'être
// réécrit. Désactivée : arrêté et délié. Ces étapes sont non critiques, comme
// l'activation d'un service : un timer qui refuse de démarrer ne défait pas le
// déploiement du site, et l'écart reste visible au plan suivant.
func (p *Provider) activationStep(proj *model.Project, obs TimerObserved, t timer, rewritten bool) *engine.Step {
	name := TimerUnit(proj.ID(), t.Name)
	resource := "cron/activation/" + t.Name
	link := filepath.Join(p.timersWants(), name)
	if !t.Enabled {
		if !obs.Enabled[name] && !obs.Active[name] {
			return engine.NewStep(resource, engine.NoOp, fmt.Sprintf("tâche %s désactivée", t.Name))
		}
		s := engine.NewStep(resource, engine.Delete, fmt.Sprintf("arrêt et désactivation de %s", name))
		s.Critical = false
		s.Apply = func(ctx context.Context) error {
			if err := p.systemctl(ctx, "stop", name); err != nil {
				return err
			}
			if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		s.Reload = []string{"systemd:daemon-reload"}
		return s
	}
	switch {
	case !obs.Enabled[name]:
		s := engine.NewStep(resource, engine.Create, fmt.Sprintf("activation et démarrage de %s", name))
		s.Critical = false
		// systemd doit avoir relu l'unité qu'ogs vient d'écrire.
		s.FlushReloads = true
		s.Apply = func(ctx context.Context) error {
			// Le démarrage précède le lien (D121) : posé d'abord, une interruption
			// laissait un timer « activé » que rien n'avait démarré.
			started := p.systemctl(ctx, "start", name)
			if started != nil && ctx.Err() != nil {
				return started
			}
			if err := fs.EnsureDir(filepath.Dir(link), 0o755, fs.KeepOwner); err != nil {
				return errors.Join(started, err)
			}
			target := filepath.Join(p.Paths.SystemdDir(), name)
			if err := os.Symlink(target, link); err != nil && !os.IsExist(err) {
				return errors.Join(started, err)
			}
			return started
		}
		s.Compensate = func(ctx context.Context) error {
			_ = p.systemctl(ctx, "stop", name)
			if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		s.Reload = []string{"systemd:daemon-reload"}
		return s
	case obs.Live && !obs.Active[name]:
		s := engine.NewStep(resource, engine.Update, fmt.Sprintf("démarrage de %s, arrêté", name))
		s.Critical = false
		s.FlushReloads = true
		s.Apply = func(ctx context.Context) error { return p.systemctl(ctx, "start", name) }
		return s
	case rewritten:
		// Un timer actif garde l'échéance qu'il a calculée : la relance lui fait
		// relire son horaire. Elle ne déclenche pas la tâche.
		s := engine.NewStep(resource, engine.Update, fmt.Sprintf("relance de %s sur son nouvel horaire", name))
		s.Critical = false
		s.FlushReloads = true
		s.Apply = func(ctx context.Context) error { return p.systemctl(ctx, "restart", name) }
		return s
	}
	return engine.NewStep(resource, engine.NoOp, fmt.Sprintf("timer %s actif", name))
}

// TimerFiles énumère les fichiers d'unité de tâche qu'ogs a écrits pour un
// projet, reconnus à leur en-tête et jamais à leur nom (D76).
func (p *Provider) TimerFiles(id string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(p.Paths.SystemdDir(), "ogs-*"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, path := range matches {
		if !strings.HasSuffix(path, ".service") && !strings.HasSuffix(path, ".timer") {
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
		if ownsTimerResource(resource) {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

func ownsTimerResource(resource string) bool {
	return strings.HasPrefix(resource, "cron/service/") || strings.HasPrefix(resource, "cron/timer/")
}

// staleTimerSteps retire les unités des tâches que le projet ne déclare plus :
// le timer est arrêté et délié, puis les deux fichiers partent sous les cinq
// états. Le service n'est pas arrêté : une exécution en cours va à son terme,
// systemd gardant l'unité chargée jusque-là.
func (p *Provider) staleTimerSteps(proj *model.Project, obs TimerObserved, wanted map[string]bool) ([]*engine.Step, error) {
	paths, err := p.TimerFiles(proj.ID())
	if err != nil {
		return nil, err
	}
	var steps []*engine.Step
	for _, path := range paths {
		if wanted[path] {
			continue
		}
		path := path
		name := filepath.Base(path)
		_, resource, _ := fs.ManagedResource(path)
		if strings.HasSuffix(name, ".timer") && (obs.Enabled[name] || obs.Active[name]) {
			s := engine.NewStep("cron/activation/"+strings.TrimPrefix(resource, "cron/timer/"), engine.Delete,
				fmt.Sprintf("arrêt et désactivation de %s, tâche retirée", name))
			link := filepath.Join(p.timersWants(), name)
			s.Apply = func(ctx context.Context) error {
				if err := p.systemctl(ctx, "stop", name); err != nil {
					return err
				}
				if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
					return err
				}
				return nil
			}
			s.Reload = []string{"systemd:daemon-reload"}
			steps = append(steps, s)
		}
		s, err := removal.File{
			Resource: resource,
			Summary:  "unité obsolète " + name,
			Path:     path,
			Project:  proj.ID(),
			Force:    p.Force,
			Backups:  p.Paths.BackupsDir(),
			Now:      p.now,
			Reload:   []string{"systemd:daemon-reload"},
			Links:    func() []string { return p.linksTo(path) },
			Owns:     ownsTimerResource,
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

// linksTo énumère les liens de timers.target.wants qui désignent un fichier.
func (p *Provider) linksTo(path string) []string {
	entries, err := os.ReadDir(p.timersWants())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		link := filepath.Join(p.timersWants(), e.Name())
		if target, err := os.Readlink(link); err == nil && filepath.Clean(target) == path {
			out = append(out, link)
		}
	}
	return out
}

// systemctl pilote systemd ; rien en mode simulé, où les liens suffisent à
// rendre l'état observable.
func (p *Provider) systemctl(ctx context.Context, args ...string) error {
	if p.Exec == nil || p.Exec.Simulated() {
		return nil
	}
	_, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: args})
	return err
}

// sortTimerSteps ordonne les étapes selon le cycle de vie : journaux et
// fichiers avant l'activation, arrêt avant le retrait des fichiers.
func sortTimerSteps(steps []*engine.Step) {
	rang := func(s *engine.Step) int {
		suppression := s.Action == engine.Delete
		switch {
		case strings.HasPrefix(s.Resource, "cron/log/"):
			return 0
		case strings.HasPrefix(s.Resource, "cron/service/"), strings.HasPrefix(s.Resource, "cron/timer/"):
			if suppression {
				return 4
			}
			return 1
		case strings.HasPrefix(s.Resource, "cron/activation/"):
			if suppression {
				return 3
			}
			return 2
		}
		return 5 // signalements
	}
	sort.SliceStable(steps, func(i, j int) bool {
		if ri, rj := rang(steps[i]), rang(steps[j]); ri != rj {
			return ri < rj
		}
		return steps[i].Resource < steps[j].Resource
	})
}
