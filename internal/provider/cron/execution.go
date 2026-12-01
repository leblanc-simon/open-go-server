package cron

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"leblanc.io/open-go-server/internal/exec"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
)

// Ce fichier porte l'exécution immédiate d'une tâche (D142) : « ogs cron run »
// démarre le service de la tâche, celui-là même que lance son timer, et attend
// sa fin. Lancer la commande à part la faisait tourner hors de l'unité — sortie
// absente du journal, stderr perdu, aucun cgroup, une exécution que ni systemd
// ni « cron list » ne voyaient.

// ErrUnitAbsent dit que le service d'une tâche n'est pas encore écrit : la
// déclaration précède l'apply.
var ErrUnitAbsent = errors.New("unité absente")

// ErrUnitForeign dit que le fichier au nom du service n'est pas celui qu'ogs a
// écrit pour cette tâche : il n'est jamais démarré à sa place.
var ErrUnitForeign = errors.New("unité étrangère")

// Execution décrit ce que « ogs cron run » démarre.
type Execution struct {
	// Unit est le nom du service de la tâche.
	Unit string
	// Log est le journal où le service écrit : celui de l'unité en place, qui
	// peut précéder un changement de « log: » pas encore appliqué.
	Log string
	// Drift nomme l'écart entre l'unité en place et la déclaration, vide quand
	// elle est conforme. C'est l'unité en place qui s'exécute : c'est elle que le
	// timer lancerait.
	Drift string
}

// PrepareRun désigne le service à démarrer pour une tâche. Les refus du plan
// valent aussi ici : une tâche que le plan refuse ne s'exécute pas à la main.
func (p *Provider) PrepareRun(proj *model.Project, name string) (Execution, error) {
	timers, err := p.timers(proj)
	if err != nil {
		return Execution{}, err
	}
	var t *timer
	for i := range timers {
		if timers[i].Name == name {
			t = &timers[i]
		}
	}
	if t == nil {
		return Execution{}, fmt.Errorf("aucune tâche %q dans %s", name, proj.ID())
	}
	unit := ServiceUnit(proj.ID(), name)
	path := filepath.Join(p.Paths.SystemdDir(), unit)
	content, err := p.buildService(proj, *t)
	if err != nil {
		return Execution{}, err
	}
	state, err := fs.Inspect(path, content)
	if err != nil {
		return Execution{}, err
	}
	switch state {
	case fs.StateAbsent:
		return Execution{}, fmt.Errorf("tâche %s : %w (%s)", name, ErrUnitAbsent, path)
	case fs.StateForeign:
		return Execution{}, fmt.Errorf("tâche %s : %w, %s n'est pas géré par ogs", name, ErrUnitForeign, path)
	}
	// Un fichier ne revient à une tâche que par son en-tête, jamais par son nom
	// (D76).
	owner, resource, err := fs.ManagedResource(path)
	if err != nil {
		return Execution{}, err
	}
	if owner != proj.ID() || resource != "cron/service/"+name {
		return Execution{}, fmt.Errorf("tâche %s : %w, %s est marqué pour %s (%s)",
			name, ErrUnitForeign, path, orDash(owner), orDash(resource))
	}
	ex := Execution{Unit: unit, Log: t.Log}
	if log := unitLog(path); log != "" {
		ex.Log = log
	}
	switch state {
	case fs.StateOutdated:
		ex.Drift = fmt.Sprintf("l'unité %s ne suit pas la déclaration : elle s'exécute telle quelle, "+
			"« ogs apply %s » la met à jour", unit, proj.ID())
	case fs.StateHandEdited:
		ex.Drift = fmt.Sprintf("l'unité %s a été retouchée à la main : c'est elle qui s'exécute", unit)
	}
	return ex, nil
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// unitLog lit le journal que désigne « StandardOutput=append: » dans l'unité
// écrite, vide s'il n'y en a pas.
func unitLog(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "StandardOutput=append:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// SystemdBooted dit si systemd est le gestionnaire du système : une tâche ne
// s'exécute que par son unité.
func SystemdBooted() bool { return systemdBooted() }

// ServiceState rend l'état actif du service d'une tâche (« inactive »,
// « activating »…), vide hors systemd.
func (p *Provider) ServiceState(ctx context.Context, unit string) (string, error) {
	if p.Exec == nil || p.Exec.Simulated() {
		return "", nil
	}
	res, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: []string{
		"show", "--property=ActiveState", "--value", "--", unit,
	}})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

// Running dit qu'un état actif est celui d'une exécution en cours.
func Running(state string) bool {
	switch state {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

// StartAndWait démarre le service d'une tâche et attend sa fin : le code de
// retour est celui de la tâche. Le service est « Type=oneshot », dont le
// démarrage ne s'achève qu'à la fin d'ExecStart : « systemctl start » attend
// donc de lui-même. « --wait » n'y ajouterait rien, et exige le bus D-Bus du
// système, absent d'une machine sans le paquet dbus — « start » passe par le
// socket privé de systemd. Le timer et cette exécution partagent l'unité :
// systemd ne lance jamais deux fois le même service.
func (p *Provider) StartAndWait(ctx context.Context, unit string) error {
	return p.systemctl(ctx, "start", "--", unit)
}

// StopRun arrête l'exécution en cours d'une tâche — systemd tue tout son
// cgroup — et acquitte l'échec qu'en garde le service : un arrêt voulu n'est
// pas une tâche en échec (« cron list », doctor).
func (p *Provider) StopRun(ctx context.Context, unit string) error {
	if err := p.systemctl(ctx, "stop", "--", unit); err != nil {
		return err
	}
	_ = p.systemctl(ctx, "reset-failed", "--", unit)
	return nil
}

// RunOutcome décrit l'issue de la dernière exécution d'un service : le
// résultat de systemd (« exit-code », « signal », « timeout »…) et le code de
// sortie du processus principal.
func (p *Provider) RunOutcome(ctx context.Context, unit string) (result string, status int) {
	if p.Exec == nil || p.Exec.Simulated() {
		return "", 0
	}
	res, err := p.Exec.Run(ctx, exec.Command{Name: "systemctl", Args: []string{
		"show", "--property=Result", "--property=ExecMainStatus", "--", unit,
	}})
	if err != nil {
		return "", 0
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "Result":
			result = value
		case "ExecMainStatus":
			status, _ = strconv.Atoi(value)
		}
	}
	return result, status
}
