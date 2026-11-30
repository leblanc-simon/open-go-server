package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"leblanc.io/open-go-server/internal/config"
	"leblanc.io/open-go-server/internal/engine"
	"leblanc.io/open-go-server/internal/exec"
	"leblanc.io/open-go-server/internal/fs"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
	"leblanc.io/open-go-server/internal/provider/removal"
	runtimeprov "leblanc.io/open-go-server/internal/provider/runtime"
	"leblanc.io/open-go-server/internal/provider/verify"
	"leblanc.io/open-go-server/internal/store"
	"leblanc.io/open-go-server/internal/template"
)

// ServiceName est le nom du service applicatif d'un projet.
const ServiceName = "app"

// DefaultTimeout est le délai d'attente de disponibilité.
const DefaultTimeout = 30 * time.Second

// Provider réconcilie l'application non-PHP d'un projet.
type Provider struct {
	Paths     config.Paths
	Exec      exec.Executor
	Templates *template.Set
	Store     *store.Store
	Installer *Installer
	Now       func() time.Time
	// Force autorise l'écrasement de l'unité applicative qu'ogs n'a pas écrite,
	// après sauvegarde horodatée (§6.4). Sans lui, le refus n'aurait aucune porte
	// de sortie et l'apply du projet resterait bloqué.
	Force bool
	// Owner résout le compte du projet, à qui appartiennent les liens gérés : ils
	// vivent dans un répertoire de l'utilisateur (D70). Nil, ou en mode simulé,
	// le propriétaire n'est pas changé.
	Owner func(*model.Project) (uid, gid int, err error)
	// Listeners énumère les écoutes TCP de la machine, avec leur compte. Nil, le
	// noyau est lu (/proc/net), sauf en mode simulé où rien ne l'est (D94).
	Listeners func() ([]Listener, error)

	recovered   sync.Once
	recoveryErr error
}

// linkOwner est le propriétaire des liens gérés d'un projet.
func (p *Provider) linkOwner(proj *model.Project) fs.Owner {
	if p.Owner == nil || (p.Exec != nil && p.Exec.Simulated()) {
		return fs.KeepOwner
	}
	uid, gid, err := p.Owner(proj)
	if err != nil {
		return fs.KeepOwner
	}
	return fs.Owner{UID: uid, GID: gid}
}

// setLink pose un lien géré dans le répertoire des liens, sans jamais suivre de
// lien : ce répertoire appartient à l'utilisateur, qui pourrait sinon y
// substituer un lien et faire écrire root où il veut.
func (p *Provider) setLink(proj *model.Project, name, target string) error {
	return fs.SymlinkAt(proj.Spec.Layout.Root, model.LinkDir, name, target, p.linkOwner(proj), p.Force)
}

// setVenvLink pose ~/.venv, à la racine du home, par le même chemin sûr. Il ne
// remplace jamais autre chose qu'un lien, --force compris : un répertoire réel
// à ce nom est le venv de quelqu'un (D123).
func (p *Provider) setVenvLink(proj *model.Project, target string) error {
	return fs.SymlinkAt(proj.Spec.Layout.Root, ".", VenvLinkName, target, p.linkOwner(proj), false)
}

// readLink observe un lien géré par le même chemin sûr.
func readLink(proj *model.Project, name string) string {
	kind, target, err := fs.LinkStateAt(proj.Spec.Layout.Root, model.LinkDir, name)
	if err != nil || kind != fs.EntrySymlink {
		return ""
	}
	return target
}

// Name identifie le provider.
func (p *Provider) Name() string { return "app" }

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Endpoint décrit le point d'écoute d'une application.
type Endpoint struct {
	// Socket est le chemin du socket Unix, s'il est employé.
	Socket string
	// Address est l'adresse TCP, sinon.
	Address string
	// Port est le numéro attribué, y compris en mode socket : il identifie
	// l'application dans l'inventaire.
	Port int
}

// Unix indique si l'écoute passe par un socket.
func (e Endpoint) Unix() bool { return e.Socket != "" }

// Target renvoie la cible à employer dans une configuration de proxy.
func (e Endpoint) Target() string {
	if e.Unix() {
		return e.Socket
	}
	return e.Address
}

// Applies indique si le projet relève de ce provider.
func Applies(proj *model.Project) bool {
	at, err := proj.AppType()
	if err != nil {
		return false
	}
	return at.Runtime != ""
}

// Endpoint calcule le point d'écoute. Le socket Unix est le défaut : ses
// permissions restreignent l'accès au serveur web et au projet, alors qu'un port
// TCP local est joignable par tout utilisateur de la machine (D36).
func (p *Provider) Endpoint(proj *model.Project) (Endpoint, error) {
	at, err := proj.AppType()
	if err != nil {
		return Endpoint{}, err
	}
	if at.Runtime == "" {
		return Endpoint{}, fmt.Errorf("le projet %s n'a pas d'application supervisée", proj.ID())
	}
	port, err := p.port(proj, at.Runtime)
	if err != nil {
		return Endpoint{}, err
	}
	listen := proj.Spec.App.Listen
	if listen == "" {
		// Un binaire Go écoute sur un port : il n'a pas de convention de socket, et
		// l'imposer supposerait une coopération du code applicatif. Une commande
		// custom est dans le même cas, ogs ne sachant rien de ce qu'elle lance.
		if at.Runtime == RuntimeGo || at.Runtime == RuntimeCustom || at.Runtime == RuntimeJava {
			listen = "port"
		} else {
			listen = "socket"
		}
	}
	switch listen {
	case "socket":
		return Endpoint{
			Socket: filepath.Join(p.Paths.ProjectRunDir(proj.ID()), "app.sock"),
			Port:   port,
		}, nil
	case "port":
		return Endpoint{Address: fmt.Sprintf("127.0.0.1:%d", port), Port: port}, nil
	}
	return Endpoint{}, fmt.Errorf("mode d'écoute %q inconnu (socket ou port)", listen)
}

// port attribue le numéro de l'application, selon la norme 2<runtime><incrément>.
func (p *Provider) port(proj *model.Project, runtime string) (int, error) {
	code, ok := naming.RuntimeCode[runtime]
	if !ok {
		return 0, fmt.Errorf("runtime %q sans code de numérotation", runtime)
	}
	min, err := naming.AppPort(runtime, 1)
	if err != nil {
		return 0, err
	}
	max, err := naming.AppPort(runtime, 999)
	if err != nil {
		return 0, err
	}
	_ = code
	if p.Store == nil {
		return min, nil
	}
	// Les ports que portent les unités écrites passent avant toute attribution :
	// sans quoi le premier projet calculé prendrait, sur une base perdue, le port
	// en service chez un voisin (D94).
	p.recovered.Do(func() { p.recoveryErr = p.recoverPorts() })
	if p.recoveryErr != nil {
		return 0, fmt.Errorf("reprise des ports des unités applicatives : %w", p.recoveryErr)
	}
	inUse := p.PortsInUse()
	return p.Store.Allocate("app-"+runtime, proj.ID(), ServiceName, min, max,
		func(n int) bool { return inUse[n] })
}

// Observed est l'état réel de l'application.
type Observed struct {
	RuntimeInstalled bool
	LinkTarget       string
	// BundleLinkTarget est la cible du lien bundle, propre à Ruby : l'unité y
	// invoque le lanceur, jamais l'interpréteur.
	BundleLinkTarget string
	// VenvLinkTarget est la cible de ~/.venv, propre à Python ; VenvLinkOther dit
	// que ce nom porte autre chose qu'un lien (D123).
	VenvLinkTarget string
	VenvLinkOther  bool
	// UnitUsesVenv dit que l'unité écrite lance déjà ~/.venv/bin/python : elle
	// n'est jamais ramenée vers ~/.local/bin/python, qui n'active aucun venv.
	UnitUsesVenv bool
	// RunDirMode est le mode du répertoire d'exécution, ou zéro s'il est absent.
	RunDirMode  os.FileMode
	UnitPresent bool
	Listening   bool
	// Foreign nomme le compte étranger qui tient le port du projet, vide sinon :
	// une connexion qui aboutit ne dit pas qui répond (D94).
	Foreign  string
	Endpoint Endpoint
	// EnvFile est l'état du fichier d'environnement, observé seulement quand le
	// projet le demande.
	EnvFile EnvFileState
}

// EnvFileState décrit le fichier d'environnement d'un projet (D75).
type EnvFileState struct {
	Present bool
	// Regular est faux pour un lien ou un répertoire : systemd suivrait le lien en
	// root, et c'est précisément ce que l'emplacement réservé doit exclure.
	Regular bool
	Mode    os.FileMode
	UID     int
}

// envFileMode est le mode du fichier d'environnement : systemd le lit en root
// avant de changer d'identité, le projet n'a pas à le lire lui-même. C'est aussi
// le régime qu'« ogs harden » impose sous /etc/ogs ; deux juges en désaccord sur
// un même chemin feraient osciller le plan.
const envFileMode os.FileMode = 0o600

// Observe inspecte le runtime, le lien et le point d'écoute.
func (p *Provider) Observe(_ context.Context, proj *model.Project) (Observed, error) {
	obs := Observed{}
	at, err := proj.AppType()
	if err != nil || at.Runtime == "" {
		return obs, nil
	}
	endpoint, err := p.Endpoint(proj)
	if err != nil {
		return obs, err
	}
	obs.Endpoint = endpoint
	obs.RuntimeInstalled = at.Runtime == RuntimeGo || !managed(at.Runtime) ||
		Installed(proj.Spec.Layout.Root, at.Runtime, proj.Spec.App.Runtime)
	if managed(at.Runtime) {
		obs.LinkTarget = readLink(proj, LinkName(at.Runtime))
	}
	if proj.Spec.App.EnvFile {
		obs.EnvFile = observeEnvFile(p.Paths.EnvFile(proj.ID()))
	}
	if at.Runtime == RuntimeRuby {
		obs.BundleLinkTarget = readLink(proj, LinkBundle)
	}
	if at.Runtime == RuntimePython {
		kind, target, err := fs.LinkStateAt(proj.Spec.Layout.Root, ".", VenvLinkName)
		switch {
		case err != nil:
		case kind == fs.EntrySymlink:
			obs.VenvLinkTarget = target
		case kind == fs.EntryOther:
			obs.VenvLinkOther = true
		}
	}
	if info, err := os.Stat(p.Paths.ProjectRunDir(proj.ID())); err == nil && info.IsDir() {
		obs.RunDirMode = info.Mode().Perm()
	}
	if _, err := os.Stat(p.unitPath(proj)); err == nil {
		obs.UnitPresent = true
		if at.Runtime == RuntimePython {
			obs.UnitUsesVenv = unitUsesVenv(p.unitPath(proj), proj)
		}
	}
	obs.Listening = p.listening(endpoint)
	if obs.Foreign, err = p.foreignListener(proj, endpoint); err != nil {
		return obs, err
	}
	return obs, nil
}

// observeEnvFile relit le fichier sans suivre de lien.
func observeEnvFile(path string) EnvFileState {
	info, err := os.Lstat(path)
	if err != nil {
		return EnvFileState{}
	}
	st := EnvFileState{Present: true, Regular: info.Mode().IsRegular(), Mode: info.Mode().Perm(), UID: -1}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.UID = int(sys.Uid)
	}
	return st
}

// UnitPath renvoie le chemin de l'unité applicative d'un projet.
func (p *Provider) UnitPath(proj *model.Project) string { return p.unitPath(proj) }

func (p *Provider) unitPath(proj *model.Project) string {
	return filepath.Join(p.Paths.SystemdDir(),
		fmt.Sprintf("ogs-%s-%s@.service", proj.ID(), ServiceName))
}

// listening vérifie que le point d'écoute répond.
func (p *Provider) listening(e Endpoint) bool {
	if e.Unix() {
		if _, err := os.Stat(e.Socket); err != nil {
			return false
		}
		conn, err := net.DialTimeout("unix", e.Socket, time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
	conn, err := net.DialTimeout("tcp", e.Address, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Build calcule le contenu de l'unité applicative.
func (p *Provider) Build(proj *model.Project, endpoint Endpoint) ([]byte, error) {
	return p.build(proj, endpoint, false)
}

// build calcule l'unité ; avec legacyPython, une application Python garde la
// commande d'avant D123, par ~/.local/bin/python (legacyPythonCommand).
func (p *Provider) build(proj *model.Project, endpoint Endpoint, legacyPython bool) ([]byte, error) {
	at, err := proj.AppType()
	if err != nil {
		return nil, err
	}
	command, err := p.command(proj, at.Runtime, endpoint, legacyPython)
	if err != nil {
		return nil, err
	}
	envFile := ""
	if proj.Spec.App.EnvFile {
		envFile = p.Paths.EnvFile(proj.ID())
	}
	env := map[string]string{}
	for k, v := range proj.Spec.App.Env {
		env[k] = v
	}
	// Le point d'écoute est transmis par l'environnement : c'est le code
	// applicatif qui décide, et ogs ne peut pas le lui imposer (§7.11.3).
	own := map[string]string{}
	if endpoint.Unix() {
		own["SOCKET_PATH"] = endpoint.Socket
	} else {
		own["HOST"] = "127.0.0.1"
		own["PORT"] = strconv.Itoa(endpoint.Port)
		own["LISTEN_ADDR"] = endpoint.Address
		if at.Runtime == RuntimeJava {
			// Spring Boot lit server.port et server.address par ces variables :
			// l'application écoute là où ogs relaie, sans configuration.
			own["SERVER_PORT"] = strconv.Itoa(endpoint.Port)
			own["SERVER_ADDRESS"] = "127.0.0.1"
		}
	}
	for k, v := range own {
		env[k] = v
	}
	if err := expandEndpoint(env, proj.Spec.App.Env, own); err != nil {
		return nil, err
	}
	body, err := p.Templates.Render("systemd/app.service", map[string]any{
		"Description": fmt.Sprintf("ogs %s — application %s", proj.ID(), at.Runtime),
		"Target":      fmt.Sprintf("ogs-%s.target", proj.ID()),
		"Identifier":  fmt.Sprintf("ogs-%s-%s", proj.ID(), ServiceName),
		"User":        proj.Spec.User.Name,
		"Group":       proj.Spec.User.Group,
		"Workdir":     filepath.Join(proj.Spec.Layout.Root, "www"),
		"Command":     command,
		"Environment": env,
		"EnvFile":     envFile,
		"RestartSec":  "5",
		"StopTimeout": "30",
		"RunDir":      p.Paths.ProjectRunDir(proj.ID()),
	})
	if err != nil {
		return nil, err
	}
	return fs.Render(fs.Header{
		Project:   proj.ID(),
		Resource:  "app/" + ServiceName,
		Generated: p.now(),
		Template:  p.Templates.OverridePath("systemd/app.service"),
	}, body, "#"), nil
}

// endpointVars sont les variables du point d'écoute qu'une valeur de
// « spec.app.env » peut référencer par « ${NOM} » (D141).
var endpointVars = []string{"PORT", "HOST", "LISTEN_ADDR", "SOCKET_PATH"}

// expandEndpoint remplace, dans les valeurs déclarées, les références
// « ${PORT} », « ${HOST} », « ${LISTEN_ADDR} » et « ${SOCKET_PATH} » par ce
// qu'ogs transmet à l'unité. systemd ne développe rien dans « Environment= » :
// une application qui lit son port sous un autre nom — MB_JETTY_PORT pour
// Metabase — devait le recopier à la main depuis l'unité écrite. Toute autre
// référence reste telle quelle. Une variable que le mode d'écoute ne fournit pas
// — « ${PORT} » sous un socket — est refusée : développée en chaîne vide,
// l'application démarrerait sur son port par défaut, que le vhost ne relaie pas.
func expandEndpoint(env, declared, endpoint map[string]string) error {
	keys := make([]string, 0, len(declared))
	for k := range declared {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, own := endpoint[k]; own {
			// ogs a posé la sienne par-dessus : rien de déclaré n'y survit.
			continue
		}
		v := declared[k]
		for _, name := range endpointVars {
			ref := "${" + name + "}"
			if !strings.Contains(v, ref) {
				continue
			}
			value, ok := endpoint[name]
			if !ok {
				return fmt.Errorf("spec.app.env.%s : %s n'est pas fourni par le mode d'écoute de cette "+
					"application (socket : SOCKET_PATH ; port : PORT, HOST, LISTEN_ADDR)", k, ref)
			}
			v = strings.ReplaceAll(v, ref, value)
		}
		env[k] = v
	}
	return nil
}

// command construit la ligne d'exécution selon le runtime.
func (p *Provider) command(proj *model.Project, runtime string, endpoint Endpoint, legacyPython bool) (string, error) {
	link := LinkPath(proj.Spec.Layout.Root, runtime)
	entry := proj.Spec.App.Entrypoint
	switch runtime {
	case RuntimeCustom:
		// Recopiée telle quelle : la validation en a écarté ce qui ferait déborder
		// la ligne ExecStart, et systemd y développe ${PORT} ou ${SOCKET_PATH}.
		if strings.TrimSpace(proj.Spec.App.Command) == "" {
			return "", fmt.Errorf("le type custom exige une commande (spec.app.command)")
		}
		return strings.TrimSpace(proj.Spec.App.Command), nil
	case RuntimeGo:
		// Le lien pointe vers le binaire déployé : le remplacer puis redémarrer
		// constitue une bascule atomique.
		return link, nil
	case RuntimeNode:
		if entry == "" {
			entry = "server.js"
		}
		return link + " " + entry, nil
	case RuntimePython:
		if entry == "" {
			entry = "app:app"
		}
		bind := "127.0.0.1:" + strconv.Itoa(endpoint.Port)
		if endpoint.Unix() {
			bind = "unix:" + endpoint.Socket
		}
		// La ligne de commande maîtrise le point d'écoute : contrairement à Node,
		// il n'y a pas à espérer que le code applicatif lise une variable.
		// L'interpréteur est celui du venv, atteint par le lien de répertoire
		// ~/.venv : par ~/.local/bin/python, Python ne trouve pas pyvenv.cfg et
		// lance l'interpréteur de base, sans les modules du venv (D123).
		python := VenvPython(proj.Spec.Layout.Root)
		if legacyPython {
			python = link
		}
		return fmt.Sprintf("%s -m %s --bind %s --workers 2 %s", python, AppModule, bind, entry), nil
	case RuntimeJava:
		if entry == "" {
			entry = "app.jar"
		}
		// $JAVA_OPTS est développé par systemd en autant de mots qu'il en porte,
		// aucun s'il est vide : la mémoire de la JVM (-Xmx) se règle par
		// spec.app.env ou le fichier d'environnement, sans réécrire l'unité.
		return link + " $JAVA_OPTS -jar " + entry, nil
	case RuntimeRuby:
		bind := "tcp://127.0.0.1:" + strconv.Itoa(endpoint.Port)
		if endpoint.Unix() {
			bind = "unix://" + endpoint.Socket
		}
		// « bundle » est un exécutable, non un programme d'une ligne : « ruby -e »
		// évaluerait ce mot comme du code (NameError) et puma ne démarrerait
		// jamais. Contrairement au « -m » de Python, « -e » n'est pas un
		// commutateur de module. D'où un second lien géré, à côté du lien ruby.
		cmd := bundleLinkPath(proj) + " exec puma"
		if entry != "" {
			// L'entrypoint d'un projet Ruby est le fichier de configuration de puma :
			// l'ignorer sans un mot, comme on le faisait, laissait croire qu'il
			// s'appliquait.
			cmd += " -C " + entry
		}
		// Le bind vient après : une option de ligne de commande l'emporte sur le
		// fichier de configuration, et c'est ogs qui décide du point d'écoute.
		return cmd + " -b " + bind, nil
	}
	return "", fmt.Errorf("runtime %q inconnu", runtime)
}

// Plan calcule les étapes : runtime, lien, unité, puis attente de disponibilité.
func (p *Provider) Plan(_ context.Context, proj *model.Project, obs Observed) ([]*engine.Step, error) {
	at, err := proj.AppType()
	if err != nil || at.Runtime == "" {
		return nil, nil
	}
	endpoint := obs.Endpoint
	var steps []*engine.Step

	// 0. Le répertoire d'exécution, qui porte le socket. Le fichier tmpfiles le
	// déclare aussi — il le recrée après un redémarrage, /run étant un tmpfs vidé
	// — mais il appartient au plan de parc, exécuté après tous les projets :
	// l'instance aurait démarré avant que le répertoire de son socket existe, et
	// l'attente de disponibilité aurait accusé le code applicatif d'un échec qui
	// n'est pas le sien.
	steps = append(steps, p.runDirStep(proj, obs))

	// Une application custom n'a ni runtime ni lien : ogs lance la commande
	// déclarée, sans rien savoir de ce qu'elle désigne.
	if managed(at.Runtime) {
		runtimeSteps, err := p.runtimeSteps(proj, at, obs)
		if err != nil {
			return nil, err
		}
		steps = append(steps, runtimeSteps...)
	}

	// 3. Le fichier d'environnement, avant l'unité qui le nomme : systemd refuse
	// de démarrer un service dont l'EnvironmentFile manque.
	if proj.Spec.App.EnvFile {
		steps = append(steps, p.envFileStep(proj, obs))
	}

	// 4. L'unité.
	s, err := p.unitStep(proj, at, endpoint, p.legacyPythonCommand(proj, at, obs))
	if err != nil {
		return nil, err
	}
	steps = append(steps, s)

	return steps, nil
}

// runtimeSteps produit l'installation du runtime et les liens gérés.
func (p *Provider) runtimeSteps(proj *model.Project, at model.AppType, obs Observed) ([]*engine.Step, error) {
	var steps []*engine.Step
	// 1. Le runtime. Son installation télécharge depuis Internet : l'étape est non
	// critique, et son échec laisse le site en place avec le service arrêté.
	if at.Runtime != RuntimeGo {
		version := proj.Spec.App.Runtime
		if version == "" {
			return nil, fmt.Errorf("le type %s exige une version de runtime (spec.app.runtime)", at.Kind)
		}
		// La version compose des chemins du home et le script d'installation
		// (D123) : refusée au plan du projet visé, jamais au chargement.
		if err := CheckVersion(version); err != nil {
			return nil, err
		}
	}
	if !obs.RuntimeInstalled {
		version := proj.Spec.App.Runtime
		s := engine.NewStep("app/runtime/"+at.Runtime, engine.Create,
			fmt.Sprintf("runtime %s %s dans le home du projet", at.Runtime, version))
		s.Critical = false
		s.Apply = func(ctx context.Context) error {
			return p.Installer.Install(ctx, proj, at.Runtime, version)
		}
		steps = append(steps, s)
	} else {
		steps = append(steps, engine.NewStep("app/runtime/"+at.Runtime, engine.NoOp,
			fmt.Sprintf("runtime %s", at.Runtime)))
	}

	// 2. Le lien géré, qui rend la version effective indépendante de l'unité.
	target := BinaryPath(proj.Spec.Layout.Root, at.Runtime, proj.Spec.App.Runtime)
	name := LinkName(at.Runtime)
	venv := ""
	if at.Runtime == RuntimePython {
		venv = PythonVenv(proj.Spec.Layout.Root, proj.Spec.App.Runtime)
	}
	if obs.LinkTarget != target {
		var checks []linkCheck
		if at.Runtime != RuntimeGo {
			checks = append(checks, p.binaryCheck(proj, target))
		}
		// Le lien de l'interpréteur bascule avec ~/.venv : un shell du projet
		// verrait sinon une version que l'application n'emploie pas.
		if venv != "" && obs.LinkTarget != "" {
			checks = append(checks, p.servesCheck(proj, venv))
		} else if venv != "" {
			checks = append(checks, p.firstLinkCheck(proj, venv))
		}
		steps = append(steps, p.linkStep(proj, obs, "app/link/"+at.Runtime, model.LinkDir+"/"+name,
			obs.LinkTarget, target, func(t string) error { return p.setLink(proj, name, t) }, checks...))
	} else {
		steps = append(steps, engine.NewStep("app/link/"+at.Runtime, engine.NoOp,
			fmt.Sprintf("lien %s/%s", model.LinkDir, name)))
	}

	// 2 ter. Le venv de Python, par un lien de répertoire que l'unité traverse
	// (D123).
	if venv != "" {
		steps = append(steps, p.venvLinkStep(proj, obs, venv))
	}

	// 2 bis. Le lanceur de Ruby. L'unité invoque « bundle exec puma » : sans ce
	// second lien, elle nommerait le bin d'une version, ce que le lien existe
	// justement pour éviter (D30).
	if at.Runtime == RuntimeRuby {
		steps = append(steps, p.bundleLinkStep(proj, obs))
	}
	return steps, nil
}

// linkCheck éprouve, à l'application, ce que désignera un lien : nil s'il peut
// basculer. plan, s'il n'est pas vide, est ce que le plan en annonce déjà.
type linkCheck struct {
	apply func() error
	plan  string
}

// simulated dit si les commandes sont simulées : rien n'y est installé, et les
// contrôles d'un lien n'auraient rien à éprouver.
func (p *Provider) simulated() bool { return p.Exec != nil && p.Exec.Simulated() }

// binaryCheck exige le binaire target, que l'installation du runtime — étape non
// critique, qui précède — devait poser (R4-22).
func (p *Provider) binaryCheck(proj *model.Project, target string) linkCheck {
	return linkCheck{apply: func() error {
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("%s absent (installation du runtime en échec ?) — « ogs runtime install %s %s », "+
				"puis « ogs apply %s »", target, proj.ID(), proj.Spec.App.Runtime, proj.ID())
		}
		return nil
	}}
}

// servesCheck exige dans venv le module que lance l'unité (B1 de la relecture,
// D123) : un venv neuf est vide, et y basculer une application qui tournait la
// fait tomber sur « No module named gunicorn ».
func (p *Provider) servesCheck(proj *model.Project, venv string) linkCheck {
	c := linkCheck{apply: func() error {
		if !VenvServes(venv) {
			return fmt.Errorf("%s ne porte pas %s, que lance l'unité — installer les dépendances : %s, "+
				"puis « ogs apply %s »", venv, AppModule, PipInstall(proj, venv), proj.ID())
		}
		return nil
	}}
	if !p.simulated() && !VenvServes(venv) {
		c.plan = fmt.Sprintf("attend %s dans %s : %s", AppModule, venv, PipInstall(proj, venv))
	}
	return c
}

// firstLinkCheck garde un premier lien vers venv — ~/.local/bin/python ou
// ~/.venv, quand aucun n'existe encore. Il n'a rien à garder sur un projet
// neuf, mais un projet d'avant D70 tournait par l'ancien .bin/python, et un
// www/.venv d'une autre version que la déclarée n'est pas repris : y poser le
// lien vers le venv neuf, vide, faisait passer l'application et les tâches que
// D116 réécrit vers ~/.local/bin/python d'un venv pourvu à un venv sans
// dépendances. Le lien n'est posé vers un venv sans le module de l'unité que si
// aucun autre venv du projet ne peut servir (ServingVenvs) ; sinon rien n'est
// posé, l'existant reste en service, et l'étape échoue sans dérouler (code 6)
// en nommant la commande pip.
func (p *Provider) firstLinkCheck(proj *model.Project, venv string) linkCheck {
	root := proj.Spec.Layout.Root
	c := linkCheck{apply: func() error {
		if VenvServes(venv) {
			return nil
		}
		if serving := ServingVenvs(root, venv); len(serving) > 0 {
			note := ""
			if legacy := legacyVenv(root); slices.Contains(serving, legacy) && ForeignLegacyVenv(root) {
				note = fmt.Sprintf(" (%s a son interpréteur hors de ce home : venv recopié par un clone "+
					"d'avant D123 ; le retirer s'il ne sert plus)", legacy)
			}
			return fmt.Errorf("%s ne porte pas %s, alors que %s, qui le porte, sert encore le projet%s — "+
				"installer les dépendances : %s, puis « ogs apply %s »", venv, AppModule,
				strings.Join(serving, ", "), note, PipInstall(proj, venv), proj.ID())
		}
		return nil
	}}
	if !p.simulated() && !VenvServes(venv) && len(ServingVenvs(root, venv)) > 0 {
		c.plan = fmt.Sprintf("attend %s dans %s : %s", AppModule, venv, PipInstall(proj, venv))
	}
	return c
}

// linkStep pose ou bascule un lien géré vers target (D123).
//
// Les contrôles portent sur ce que le lien désignera, et s'éprouvent à
// l'application, non au plan, pour qu'une installation réussie dans le même
// apply suffise. Un contrôle en échec laisse le lien en place — celui d'une
// version qui fonctionnait — et l'étape échoue sans dérouler le plan
// (engine.Tolerated, code 6) : basculer vers rien arrêtait une application en
// service pour une installation qui avait échoué en réseau (R4-22), ou vers un
// venv sans dépendances. Go n'a pas de contrôle : son binaire arrive par le
// déploiement, après le premier apply. Sous préfixe, rien n'est installé :
// aucun contrôle.
//
// Un lien changé redémarre l'application, si son unité existe déjà : l'unité
// invoque le lien, et le processus en cours garde l'ancien binaire tant qu'il
// n'est pas relancé (R1-40). Un premier lien n'a rien à redémarrer — les
// instances démarrent ensuite, par le provider d'unités —, comme une première
// unité (unitStep).
func (p *Provider) linkStep(proj *model.Project, obs Observed, resource, label, previous, target string,
	set func(string) error, checks ...linkCheck) *engine.Step {
	s := engine.NewStep(resource, engine.Create, fmt.Sprintf("lien %s → %s", label, target))
	if previous != "" {
		s.Action = engine.Update
		s.Compensate = func(context.Context) error { return set(previous) }
	}
	if p.simulated() {
		checks = nil
	}
	for _, c := range checks {
		if c.plan != "" {
			s.Summary += " — " + c.plan
		}
	}
	s.Apply = func(context.Context) error {
		for _, c := range checks {
			if err := c.apply(); err != nil {
				kept := "aucun lien n'est posé"
				if previous != "" {
					kept = "le lien reste sur " + previous
				}
				return engine.Tolerated(fmt.Errorf("%s : %s", kept, err))
			}
		}
		return set(target)
	}
	if previous != "" && obs.UnitPresent {
		s.Reload = []string{RestartTargetIntent(proj.ID())}
	}
	return s
}

// venvLinkStep pose ~/.venv vers le venv de la version déclarée (D123). Le venv
// doit porter son interpréteur ; s'il en remplace un autre — ~/.venv existait,
// ou l'application tournait déjà par ~/.local/bin/python, avant D123 —, il doit
// aussi porter le module que lance l'unité : une application en service ne
// bascule jamais sur un venv vide. Un nom ~/.venv occupé par autre chose qu'un
// lien n'est jamais remplacé.
func (p *Provider) venvLinkStep(proj *model.Project, obs Observed, venv string) *engine.Step {
	resource := "app/link/" + VenvLinkName
	path := filepath.Join(proj.Spec.Layout.Root, VenvLinkName)
	if obs.VenvLinkOther {
		s := engine.NewStep(resource, engine.Update, fmt.Sprintf("lien %s → %s — nom occupé", path, venv))
		s.Apply = func(context.Context) error {
			return engine.Tolerated(fmt.Errorf("%s existe et n'est pas un lien : ogs y pose le lien vers le venv "+
				"de Python %s, que lance l'unité ; le déplacer, puis « ogs apply %s » — l'application reste "+
				"lancée par %s", path, proj.Spec.App.Runtime, proj.ID(),
				LinkPath(proj.Spec.Layout.Root, RuntimePython)))
		}
		return s
	}
	if filepath.Clean(obs.VenvLinkTarget) == venv {
		return engine.NewStep(resource, engine.NoOp, "lien "+path)
	}
	checks := []linkCheck{p.binaryCheck(proj, filepath.Join(venv, "bin", "python"))}
	if obs.VenvLinkTarget != "" || (obs.UnitPresent && obs.LinkTarget != "") {
		checks = append(checks, p.servesCheck(proj, venv))
	} else {
		checks = append(checks, p.firstLinkCheck(proj, venv))
	}
	return p.linkStep(proj, obs, resource, path, obs.VenvLinkTarget, venv,
		func(t string) error { return p.setVenvLink(proj, t) }, checks...)
}

// unitUsesVenv dit si l'unité écrite à path lance l'interpréteur par ~/.venv.
func unitUsesVenv(path string, proj *model.Project) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), "ExecStart="+VenvPython(proj.Spec.Layout.Root)+" ")
}

// venvLinkPresent dit si ~/.venv est en place, en lien, au moment de
// l'application.
func venvLinkPresent(proj *model.Project) bool {
	kind, _, err := fs.LinkStateAt(proj.Spec.Layout.Root, ".", VenvLinkName)
	return err == nil && kind == fs.EntrySymlink
}

// legacyPythonCommand dit si l'unité d'une application Python garde la commande
// d'avant D123, par ~/.local/bin/python : le temps que ~/.venv puisse être posé
// sans arrêter ce qui tourne — l'application tournait sans ~/.venv et son venv
// ne porte pas encore le module que lance l'unité, ou le nom ~/.venv est occupé.
// Réécrire l'unité vers un ~/.venv absent l'arrêterait.
func (p *Provider) legacyPythonCommand(proj *model.Project, at model.AppType, obs Observed) bool {
	// Une unité déjà passée à ~/.venv n'y renonce jamais : ramenée vers
	// ~/.local/bin/python, l'application repartirait sans ses dépendances. Un
	// ~/.venv occupé ou absent fait alors échouer l'étape du lien (code 6), et
	// l'unité reste telle quelle.
	if at.Runtime != RuntimePython || obs.VenvLinkTarget != "" || obs.UnitUsesVenv {
		return false
	}
	if obs.VenvLinkOther {
		return true
	}
	if !obs.UnitPresent || obs.LinkTarget == "" || p.simulated() {
		return false
	}
	return !VenvServes(PythonVenv(proj.Spec.Layout.Root, proj.Spec.App.Runtime))
}

// envFileHeader est le contenu d'un fichier d'environnement créé par ogs. Il
// n'y est plus jamais écrit ensuite : le contenu appartient à l'exploitant.
const envFileHeader = `# Variables d'environnement de l'application %s, lues par systemd
# (EnvironmentFile=) avant le démarrage du service. Une affectation par ligne :
#   NOM=valeur
# ogs ne réécrit jamais ce fichier. Une modification ne prend effet qu'au
# redémarrage : ogs service restart %s
`

// EnvFileSecret est le nom sous lequel le fichier d'environnement voyage, scellé,
// dans l'archive d'un projet supprimé : il porte des secrets, et l'archive ne
// doit pas les rendre en clair.
const EnvFileSecret = "app/envfile"

// EnvFileTemplate est le modèle qu'ogs pose quand le fichier d'environnement
// manque : un fichier qui lui est identique ne porte rien de l'exploitant, et ne
// l'emporte jamais sur une copie scellée (D104).
func EnvFileTemplate(id string) []byte {
	return []byte(fmt.Sprintf(envFileHeader, id, id))
}

// CreateEnvFile crée le fichier d'environnement et son répertoire. Il ne remplace
// jamais un fichier existant (O_EXCL) : un fichier apparu entre l'observation et
// l'écriture est celui de l'exploitant, et il ne doit pas être vidé.
func CreateEnvFile(path string, content []byte) error {
	if err := fs.EnsureDir(filepath.Dir(path), 0o700, fs.KeepOwner); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, envFileMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// envFileStep pose le fichier d'environnement s'il manque, et en resserre les
// droits s'ils ont été ouverts. Il ne le réécrit jamais : ce qu'il contient —
// des secrets, le plus souvent — est l'affaire de l'exploitant.
func (p *Provider) envFileStep(proj *model.Project, obs Observed) *engine.Step {
	path := p.Paths.EnvFile(proj.ID())
	resource := "app/envfile/" + proj.ID()
	st := obs.EnvFile
	simulated := p.Exec != nil && p.Exec.Simulated()
	switch {
	case !st.Present:
		s := engine.NewStep(resource, engine.Create,
			fmt.Sprintf("fichier d'environnement %s (vide, %04o root:root)", path, envFileMode))
		s.Apply = func(context.Context) error {
			return CreateEnvFile(path, EnvFileTemplate(proj.ID()))
		}
		s.Compensate = func(context.Context) error { return os.Remove(path) }
		return s
	case !st.Regular:
		s := engine.NewStep(resource, engine.Update,
			"fichier d'environnement "+path+" — pas un fichier ordinaire")
		s.Apply = func(context.Context) error {
			return fmt.Errorf("%s n'est pas un fichier ordinaire : systemd le lirait en root "+
				"en suivant le lien, ce que l'emplacement réservé doit exclure ; "+
				"le remplacer par un fichier en %04o root:root", path, envFileMode)
		}
		return s
	case st.Mode != envFileMode || (!simulated && st.UID != 0):
		s := engine.NewStep(resource, engine.Update,
			fmt.Sprintf("fichier d'environnement %s : droits ramenés à %04o root:root (%04o constaté)",
				path, envFileMode, st.Mode))
		s.Apply = func(context.Context) error {
			if !simulated {
				if err := os.Lchown(path, 0, 0); err != nil {
					return err
				}
			}
			return os.Chmod(path, envFileMode)
		}
		return s
	}
	return engine.NewStep(resource, engine.NoOp, "fichier d'environnement "+path)
}

// unitStep produit l'étape d'écriture de l'unité applicative. Elle suit le même
// régime que celle du provider d'unités — cinq états, refus nommant --force,
// sauvegarde avant écrasement : les deux fichiers vivent dans le même
// répertoire, et le même geste d'exploitation doit y recevoir la même réponse.
func (p *Provider) unitStep(proj *model.Project, at model.AppType, endpoint Endpoint, legacyPython bool) (*engine.Step, error) {
	content, err := p.build(proj, endpoint, legacyPython)
	// Une unité en place n'est réécrite vers ~/.venv que si le lien existe à
	// l'application : l'étape du lien, qui précède, a pu échouer depuis le plan
	// (D123). Une première unité, elle, n'a rien à protéger.
	needsVenv := at.Runtime == RuntimePython && !legacyPython && !p.simulated()
	if err != nil {
		return nil, err
	}
	path := p.unitPath(proj)
	state, err := fs.Inspect(path, content)
	if err != nil {
		return nil, err
	}
	if state != fs.StateCurrent {
		summary := fmt.Sprintf("unité applicative (%s, écoute %s)", at.Runtime, describeEndpoint(endpoint))
		forced := false
		switch state {
		case fs.StateHandEdited, fs.StateForeign:
			if !p.Force {
				// Une application supervisée est un service comme un autre : son unité
				// éditée à la main porte une intention d'exploitation — une limite
				// mémoire, une variable — que l'écrasement perdrait sans un mot, en
				// redémarrant les instances dans la foulée (§6.4). Le service voisin
				// écrit par le provider d'unités refuse déjà ; les deux fichiers du même
				// répertoire ne peuvent pas répondre différemment au même geste.
				return refusStep("app/unit/"+proj.ID(), summary, path, p.Paths.BackupsDir(), state), nil
			}
			// --force : l'étape redevient une mise à jour ordinaire, annoncée comme
			// telle par « plan » avant qu'« apply » ne l'exécute. La sauvegarde n'a
			// lieu qu'à l'application : « plan » et « diff » n'écrivent rien.
			forced = true
			state = fs.StateOutdated
			summary += " — écrasement forcé (sauvegarde dans " + p.Paths.BackupsDir() + ")"
		}
		action := engine.Create
		if state != fs.StateAbsent {
			action = engine.Update
		}
		s := engine.NewStep("app/unit/"+proj.ID(), action, summary)
		s.Diff = func() (string, error) {
			current, err := os.ReadFile(path)
			if err != nil {
				return "nouveau fichier " + path, nil
			}
			return fs.UnifiedDiff(string(current), string(content), path), nil
		}
		var previous []byte
		var released []store.Allocation
		s.Apply = func(ctx context.Context) error {
			if needsVenv && state != fs.StateAbsent && !venvLinkPresent(proj) {
				return engine.Tolerated(fmt.Errorf("%s absent : l'unité %s n'est pas réécrite vers lui, "+
					"l'application garde sa commande — voir l'étape du lien %s", filepath.Join(
					proj.Spec.Layout.Root, VenvLinkName), path, VenvLinkName))
			}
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
			// Une unité refusée par systemd est rendue par l'étape même (D117).
			if err := verify.Restore(verify.SystemdUnit(ctx, p.Exec, path), path, previous, mode); err != nil {
				return verify.Tolerate(err, previous)
			}
			// L'unité ne sert plus que le port de son runtime : celui d'un runtime
			// quitté est libéré (D100), une fois l'unité réécrite.
			released = p.releaseOtherRuntimes(proj, "app-"+at.Runtime)
			return nil
		}
		s.Compensate = func(context.Context) error {
			// L'ancienne unité rendue sert de nouveau son ancien port.
			p.reclaim(released)
			// Compenser en retirant le fichier effacerait l'unité qui existait avant
			// l'étape — sous --force, celle de l'exploitant.
			if previous == nil {
				return os.Remove(path)
			}
			return fs.WriteAtomic(path, previous, 0o644, fs.KeepOwner)
		}
		s.Reload = []string{"systemd:daemon-reload"}
		if action == engine.Update {
			// Relire la définition ne relance rien : sans ce redémarrage, changer le
			// mode d'écoute ou la commande resterait écrit sans prendre effet.
			s.Reload = append(s.Reload, RestartTargetIntent(proj.ID()))
		}
		return s, nil
	}
	return engine.NewStep("app/unit/"+proj.ID(), engine.NoOp, "unité applicative"), nil
}

// releaseOtherRuntimes libère les ports que l'application tenait dans la plage
// d'un autre runtime que keep, et les rend : un projet passé de Node à Python
// gardait sinon le port 21xxx à jamais (D100).
func (p *Provider) releaseOtherRuntimes(proj *model.Project, keep string) []store.Allocation {
	if p.Store == nil {
		return nil
	}
	list, err := p.Store.ProjectAllocations(proj.ID())
	if err != nil {
		return nil
	}
	var out []store.Allocation
	for _, a := range list {
		if a.Name != ServiceName || !strings.HasPrefix(a.Scope, "app-") || a.Scope == keep {
			continue
		}
		if err := p.Store.Release(a.Scope, a.Project, a.Name); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// reclaim réinscrit des ports libérés, quand une compensation rend l'unité qui
// les servait.
func (p *Provider) reclaim(list []store.Allocation) {
	for _, a := range list {
		_, _ = p.Store.Claim(a.Scope, a.Project, a.Name, a.Number)
	}
}

// PlanStale retire l'unité applicative d'un projet qui n'a plus d'application
// supervisée — passé d'un type à runtime à un type PHP —, et libère son port
// (D100). Elle survivait sinon, invisible de « systemctl list-units » faute
// d'instance chargée, et son port restait réservé. Le retrait passe par les cinq
// états : une unité qu'ogs n'a pas écrite pour ce projet reste en place. Les
// instances sont arrêtées avant, par le provider d'unités.
func (p *Provider) PlanStale(proj *model.Project) (*engine.Step, error) {
	if Applies(proj) {
		return nil, nil
	}
	path := p.unitPath(proj)
	// L'en-tête attribue le fichier par le projet ET la ressource (D76) : un
	// service déclaré « app » porte le même nom de fichier, sous la ressource
	// « unit/app », et c'est le provider d'unités qui en décide.
	if owner, resource, err := fs.ManagedResource(path); err != nil || owner != proj.ID() ||
		resource != "app/"+ServiceName {
		return nil, nil
	}
	s, err := removal.File{
		Resource: "app/unit/" + proj.ID(),
		Summary:  "unité applicative obsolète " + path,
		Path:     path,
		Project:  proj.ID(),
		Force:    p.Force,
		Backups:  p.Paths.BackupsDir(),
		Now:      p.now,
		Reload:   []string{"systemd:daemon-reload"},
	}.Step()
	if err != nil || s == nil || s.Action != engine.Delete || p.Store == nil {
		return s, err
	}
	var released []store.Allocation
	remove, restore := s.Apply, s.Compensate
	s.Apply = func(ctx context.Context) error {
		if err := remove(ctx); err != nil {
			return err
		}
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			released = p.releaseOtherRuntimes(proj, "")
		}
		return nil
	}
	s.Compensate = func(ctx context.Context) error {
		if restore != nil {
			if err := restore(ctx); err != nil {
				return err
			}
		}
		p.reclaim(released)
		return nil
	}
	return s, nil
}

// refusStep produit l'étape qui refuse d'écraser un fichier qu'ogs n'a pas
// écrit, et distingue les deux causes : un fichier « non géré » n'a jamais porté
// la marque d'ogs ; un fichier « modifié hors ogs » a été retouché après avoir
// été généré. L'étape ne porte aucune intention de rechargement : rien ne doit
// être redémarré au nom d'une écriture qui n'a pas eu lieu. Le message est celui
// du provider d'unités, recopié plutôt qu'importé pour la même raison que
// RestartTargetIntent — les deux paquets restent découplés.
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

// runDirStep pose /run/ogs/<id>. Le mode et le propriétaire sont ceux que le
// provider runtime déclare dans /etc/tmpfiles.d : deux endroits qui décideraient
// du mode d'un même répertoire feraient osciller le plan.
func (p *Provider) runDirStep(proj *model.Project, obs Observed) *engine.Step {
	path := p.Paths.ProjectRunDir(proj.ID())
	if obs.RunDirMode == runtimeprov.ProjectRunMode.Perm() {
		return engine.NewStep("app/rundir/"+proj.ID(), engine.NoOp, "répertoire d'exécution "+path)
	}
	action := engine.Create
	if obs.RunDirMode != 0 {
		action = engine.Update
	}
	s := engine.NewStep("app/rundir/"+proj.ID(), action,
		fmt.Sprintf("répertoire d'exécution %s (%04o %s:%s)", path,
			runtimeprov.ProjectRunMode.Perm(), proj.Spec.User.Name, proj.Spec.User.Group))
	s.Apply = func(context.Context) error {
		return runtimeprov.EnsureProjectRunDir(path, proj)
	}
	s.Compensate = func(context.Context) error {
		// Seul un répertoire resté vide est retiré : un socket ou un verrou encore
		// présent appartient à un service qui tourne.
		_ = os.Remove(path)
		return nil
	}
	return s
}

// bundleLinkPath renvoie le chemin du lien vers le lanceur de Ruby.
func bundleLinkPath(proj *model.Project) string {
	return filepath.Join(model.BinDir(proj.Spec.Layout.Root), LinkBundle)
}

// bundleLinkStep pose le lien bundle à côté du lien ruby.
func (p *Provider) bundleLinkStep(proj *model.Project, obs Observed) *engine.Step {
	target := BundlePath(proj.Spec.Layout.Root, proj.Spec.App.Runtime)
	if obs.BundleLinkTarget == target {
		return engine.NewStep("app/link/"+LinkBundle, engine.NoOp, "lien "+model.LinkDir+"/"+LinkBundle)
	}
	return p.linkStep(proj, obs, "app/link/"+LinkBundle, model.LinkDir+"/"+LinkBundle, obs.BundleLinkTarget, target,
		func(t string) error { return p.setLink(proj, LinkBundle, t) }, p.binaryCheck(proj, target))
}

// RestartTargetIntent est l'intention de redémarrage groupé des unités d'un
// projet. Elle est nommée ici plutôt qu'importée du provider d'unités : la
// chaîne est un contrat entre les providers et l'orchestrateur, pas une
// dépendance de code.
func RestartTargetIntent(id string) string { return "systemd:restart-target:" + id }

// PlanHealth produit l'attente de disponibilité. Elle est séparée du reste parce
// qu'elle doit venir après le démarrage des instances, dont le provider d'unités
// a la charge : attendre avant d'avoir lancé quoi que ce soit ne pourrait
// qu'échouer, en accusant l'application à tort.
//
// restarting dit que le plan redémarre l'application — unité réécrite, lien
// changé, service modifié : l'écoute vue au plan est alors celle du processus
// qui va être arrêté, et ne dit rien de celui qui le remplace. Elle est attendue
// de nouveau, après le redémarrage (R1-40, D123).
func (p *Provider) PlanHealth(_ context.Context, proj *model.Project, obs Observed, restarting bool) (*engine.Step, error) {
	at, err := proj.AppType()
	if err != nil || at.Runtime == "" {
		return nil, nil
	}
	endpoint, err := p.Endpoint(proj)
	if err != nil {
		return nil, err
	}
	if obs.Foreign != "" {
		// Le vhost relaierait vers un autre compte : c'est une étape critique, qui
		// arrête l'apply avant l'écriture du vhost, et non l'avertissement d'une
		// application lente à démarrer.
		foreign := obs.Foreign
		s := engine.NewStep("app/health/"+proj.ID(), engine.Update,
			fmt.Sprintf("écoute de %s tenue par un autre compte", describeEndpoint(endpoint)))
		s.Apply = func(context.Context) error { return foreignError(foreign) }
		return s, nil
	}
	if obs.Listening && !restarting {
		return engine.NewStep("app/health/"+proj.ID(), engine.NoOp, "application à l'écoute"), nil
	}
	s := engine.NewStep("app/health/"+proj.ID(), engine.Create,
		fmt.Sprintf("attente de disponibilité sur %s", describeEndpoint(endpoint)))
	if obs.Listening {
		s.Action = engine.Update
		s.Summary = fmt.Sprintf("attente de disponibilité sur %s, après redémarrage", describeEndpoint(endpoint))
	}
	// Sans elle, le premier rechargement du serveur web exposerait une 502 (§7.11.6).
	s.Critical = false
	// Les redémarrages en attente doivent avoir eu lieu : autrement on attendrait
	// une application qui tourne encore avec son ancienne configuration.
	s.FlushReloads = true
	s.Apply = func(ctx context.Context) error { return p.waitReady(ctx, proj, endpoint) }
	return s, nil
}

// waitReady attend que l'application réponde, dans la limite du délai imparti.
func (p *Provider) waitReady(ctx context.Context, proj *model.Project, endpoint Endpoint) error {
	timeout := DefaultTimeout
	if proj.Spec.App.Health != nil && proj.Spec.App.Health.Timeout != "" {
		if d, err := time.ParseDuration(proj.Spec.App.Health.Timeout); err == nil {
			timeout = d
		}
	}
	if p.Exec != nil && p.Exec.Simulated() {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.listening(endpoint) {
			// Le port a pu être pris pendant le redémarrage : l'instance du projet
			// échoue alors au bind, et c'est l'étranger qui répond.
			foreign, err := p.foreignListener(proj, endpoint)
			if err != nil {
				return err
			}
			if foreign != "" {
				return foreignError(foreign)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if endpoint.Unix() {
		// Le cas le plus fréquent : l'application ignore la variable et écoute
		// ailleurs. Le message doit le dire, sinon le diagnostic est long.
		return fmt.Errorf("aucune écoute sur %s après %s : l'application lit-elle bien "+
			"SOCKET_PATH ? Sinon, déclarer « listen: port » et lire PORT",
			endpoint.Socket, timeout)
	}
	return fmt.Errorf("aucune écoute sur %s après %s : l'application écoute-t-elle sur "+
		"127.0.0.1 et le port fourni par PORT ?", endpoint.Address, timeout)
}

// foreignError est le refus d'une écoute tenue par un autre compte.
func foreignError(foreign string) error {
	return fmt.Errorf("%s : le vhost lui relaierait le trafic du site — arrêter ce processus, "+
		"puis relancer l'apply (ogs doctor le signale aussi)", foreign)
}

func describeEndpoint(e Endpoint) string {
	if e.Unix() {
		return "socket " + e.Socket
	}
	return e.Address
}

// ExposedPorts cherche les applications qui écoutent au-delà de la boucle locale.
// Une application joignable depuis l'extérieur contourne le vhost, donc le TLS,
// les en-têtes de sécurité et l'éventuelle authentification (§7.11.3).
func ExposedPorts(listeners []string) []string {
	var out []string
	for _, l := range listeners {
		host, port, err := net.SplitHostPort(strings.TrimSpace(l))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 21000 || n > 25999 {
			continue
		}
		if host == "127.0.0.1" || host == "::1" || host == "localhost" {
			continue
		}
		out = append(out, l)
	}
	return out
}

// ProxyTarget résout la cible de proxy d'un projet, pour le provider web.
func (p *Provider) ProxyTarget(proj *model.Project) (string, bool) {
	if !Applies(proj) {
		return "", false
	}
	endpoint, err := p.Endpoint(proj)
	if err != nil {
		return "", false
	}
	return endpoint.Target(), endpoint.Unix()
}
