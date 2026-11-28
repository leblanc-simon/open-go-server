package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"leblanc.io/open-go-server/internal/hook"
	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
	"leblanc.io/open-go-server/internal/provider/db"
	"leblanc.io/open-go-server/internal/spec"
)

func newProjectCommand(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "project",
		Aliases: []string{"projects"},
		Short:   "Gérer les projets",
	}
	cmd.AddCommand(
		newProjectCreateCommand(app),
		newProjectListCommand(app),
		newProjectShowCommand(app),
		newProjectExportCommand(app),
		newDeleteCommand(app),
		newRestoreCommand(app),
		newArchiveListCommand(app),
	)
	return cmd
}

func newProjectCreateCommand(app *App) *cobra.Command {
	var (
		kind    string
		envName string
		id      string
		hostOpt string
		appVer  string
		runtime string
		command string
		envFile bool
		phpVer  string
		withDB  string
		group   string
	)
	cmd := &cobra.Command{
		Use:   "create <host>",
		Short: "Déclarer un projet et écrire son fichier d'état désiré",
		Long: "Écrit /etc/ogs/projects/<id>.yaml. Rien n'est appliqué au système : c'est\n" +
			"« ogs apply » qui réconcilie. L'identifiant est dérivé du host, sauf --id.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := parseEnv(envName)
			if err != nil {
				return err
			}
			kindVal := model.AppKind(kind)
			if _, err := model.Resolve(kindVal, appVer); err != nil {
				return exitf(CodeUsage, "%s (types connus : %s)", err, kindsList())
			}
			p := model.New(args[0], env, kindVal)
			if appVer != "" {
				p.Spec.App.Version = appVer
			}
			if runtime != "" {
				// L'alias Java est résolu ici, une fois (D139).
				exact, err := app.resolveRuntime(cmd.Context(), kindRuntime(kind), runtime)
				if err != nil {
					return err
				}
				p.Spec.App.Runtime = exact
			}
			p.Spec.App.Command = command
			p.Spec.App.EnvFile = envFile
			if id != "" {
				if err := naming.ValidateIdentifier(id); err != nil {
					return exitf(CodeUsage, "%s", err)
				}
				p.Metadata.Name = id
			}
			if phpVer != "" {
				p.Spec.PHP.Pools = []model.Pool{{Name: model.MainPoolName, Version: phpVer}}
			}
			if err := setGroup(p, group); err != nil {
				return err
			}
			if hostOpt != "" {
				// Un host explicite dissocie le nom servi du host canonique.
				p.Spec.Domains = []model.Domain{{Name: hostOpt, Role: "primary"}}
			}
			app.creationSudo(p)
			if err := app.prepare(p); err != nil {
				return err
			}
			// La base est déclarée après la normalisation : son nom dérive de
			// l'identifiant du projet, qui n'est connu qu'à ce moment.
			if withDB != "" {
				switch withDB {
				case "mysql", "mariadb", "postgres":
					p.Spec.Databases = []model.Database{db.DefaultDatabase(p, withDB)}
				default:
					return exitf(CodeUsage, "moteur %q inconnu (mysql, mariadb ou postgres)", withDB)
				}
				if err := app.prepare(p); err != nil {
					return err
				}
			}

			path := app.Paths.ProjectFile(p.ID())
			if _, err := os.Stat(path); err == nil {
				return exitf(CodeConflict, "le projet %s existe déjà (%s)", p.ID(), path)
			}
			if err := naming.CheckCreatable(p.ID()); err != nil {
				return exitf(CodeValidation, "%v", err)
			}
			// Seuls comptent les conflits qui touchent le nouveau projet : une collision
			// entre deux voisins ne bloque pas une création sans rapport (D94).
			if err := app.checkFleetUniqueness(p); err != nil {
				return err
			}
			// Le home est éprouvé avant que la déclaration ne soit déposée (D95) : le
			// plan le refuserait, et la déclaration restée arrêterait tout apply du parc.
			if err := app.preexistingHome(cmd.Context(), p); err != nil {
				return err
			}
			if err := app.refuseReservedDBAccounts(p); err != nil {
				return err
			}
			if app.DryRun {
				data, err := spec.Encode(p)
				if err != nil {
					return wrap(CodeError, err)
				}
				app.printf("--dry-run : %s serait écrit avec le contenu suivant.\n\n", path)
				fmt.Fprint(app.Out, string(data))
				return nil
			}
			// Le hook « preCreate » garde la porte : il peut refuser la création
			// avant que rien n'ait été écrit.
			if _, err := app.runHook(cmd.Context(), app.hookRunner(), p, hook.PreCreate, hook.Context{}); err != nil {
				return err
			}
			if err := spec.Save(path, p); err != nil {
				return wrap(CodeError, err)
			}
			if err := app.openStore(); err == nil {
				_ = app.Audit.Record(p.ID(), "project", "project.create", "ok", path)
				// Le hook postCreate attend le premier apply réussi (D112).
				app.markDeclared(p)
			}
			at, _ := p.AppType()
			app.printf("✓ projet %s déclaré : %s\n", p.ID(), path)
			app.printf("  host       %s\n", p.Metadata.Host)
			app.printf("  home       %s\n", p.Spec.Layout.Root)
			if at.Docroot != "" {
				app.printf("  docroot    %s\n", p.Spec.Layout.Docroot)
			}
			app.printf("\nProchaine étape :\n  ogs plan %s\n  ogs apply %s\n", p.ID(), p.ID())
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&kind, "kind", string(model.KindStatic), "type d'application ("+kindsList()+")")
	f.StringVar(&appVer, "app-version", "auto", "version applicative (« auto » ou par exemple 3.4)")
	// Sans elle, un projet Node, Ruby ou Python est déclaré mais inapplicable :
	// la validation exige la version du runtime, et rien ne permettait de la
	// donner autrement qu'en éditant le fichier à la main.
	f.StringVar(&runtime, "runtime", "", "version du runtime pour Node, Ruby, Python ou Java (exemple 22.14.0, 21.0.13.1+2-tem, ou 21-tem : la dernière Java 21 de Temurin)")
	f.StringVar(&command, "command", "", "commande lancée par le service d'un projet custom (exemple '/home/x/www/bin/serveur --port ${PORT}')")
	f.BoolVar(&envFile, "env-file", false, "brancher /etc/ogs/env/<id>.env sur le service applicatif")
	f.StringVar(&envName, "env", "prod", "environnement : prod ou prep")
	f.StringVar(&id, "id", "", "forcer l'identifiant au lieu de le dériver du host")
	f.StringVar(&hostOpt, "host", "", "host servi, s'il diffère du host canonique")
	f.StringVar(&phpVer, "php", "", "version PHP du pool principal (défaut "+model.DefaultPHPVersion+")")
	f.StringVar(&withDB, "db", "", "déclarer une base : mysql, mariadb ou postgres")
	f.StringVar(&group, "group", "", groupFlagUsage)
	return cmd
}

// groupFlagUsage décrit --group, commun à « project create » et « site create ».
const groupFlagUsage = "ranger le projet dans un groupe : home sous <racine des homes>/<groupe>/, bases préfixées " +
	"« <groupe>_ » ; figé à la création (D135)"

// setGroup pose le groupe d'un projet à créer, après en avoir contrôlé le nom :
// une faute de frappe est une erreur d'usage, non une déclaration refusée.
func setGroup(p *model.Project, group string) error {
	if group == "" {
		return nil
	}
	if err := naming.ValidateGroup(group); err != nil {
		return exitf(CodeUsage, "--group : %s", err)
	}
	p.Spec.Group = group
	return nil
}

func kindsList() string {
	kinds := model.Kinds()
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = string(k)
	}
	return joinComma(out)
}

func joinComma(items []string) string {
	s := ""
	for i, v := range items {
		if i > 0 {
			s += ", "
		}
		s += v
	}
	return s
}

// projectSummary est la vue exposée par les sorties machine.
type projectSummary struct {
	ID      string   `json:"id" yaml:"id"`
	Host    string   `json:"host" yaml:"host"`
	Env     string   `json:"env" yaml:"env"`
	Kind    string   `json:"kind" yaml:"kind"`
	Group   string   `json:"group,omitempty" yaml:"group,omitempty"`
	Home    string   `json:"home" yaml:"home"`
	Docroot string   `json:"docroot,omitempty" yaml:"docroot,omitempty"`
	Domains []string `json:"domains" yaml:"domains"`
}

func summarize(p *model.Project) projectSummary {
	domains := make([]string, 0, len(p.Spec.Domains))
	for _, d := range p.Spec.Domains {
		domains = append(domains, d.Name)
	}
	return projectSummary{
		ID: p.ID(), Host: p.Metadata.Host, Env: p.Metadata.Env,
		Kind: string(p.Spec.App.Kind), Group: p.Spec.Group, Home: p.Spec.Layout.Root,
		Docroot: p.Spec.Layout.Docroot, Domains: domains,
	}
}

func newProjectListCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "Lister les projets déclarés",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Un voisin refusé ne cache pas le reste du parc : il est nommé à part
			// et compte dans le code 6 (D120).
			projects, refused, err := app.loadFleetNamed()
			if err != nil {
				return err
			}
			items := make([]projectSummary, 0, len(projects))
			for _, p := range projects {
				items = append(items, summarize(p))
			}
			err = wrap(CodeError, app.emit("ProjectList", items, nil, func(tw *tabwriter.Writer) {
				if len(items) == 0 {
					fmt.Fprintln(app.Out, "aucun projet déclaré")
					return
				}
				// La colonne du groupe (D135) n'apparaît que si un projet en a un : un
				// parc sans groupe garde sa sortie d'avant.
				grouped := slices.ContainsFunc(items, func(it projectSummary) bool { return it.Group != "" })
				if grouped {
					fmt.Fprintln(tw, "IDENTIFIANT\tHOST\tENV\tTYPE\tGROUPE\tHOME")
				} else {
					fmt.Fprintln(tw, "IDENTIFIANT\tHOST\tENV\tTYPE\tHOME")
				}
				for _, it := range items {
					if grouped {
						fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.ID, it.Host, it.Env, it.Kind,
							orValue(it.Group, "-"), it.Home)
						continue
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", it.ID, it.Host, it.Env, it.Kind, it.Home)
				}
			}))
			if err == nil && refused > 0 {
				return exitf(CodePartial, "%d déclaration(s) refusée(s), absente(s) de la liste", refused)
			}
			return err
		},
	}
}

func newProjectShowCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "Afficher le détail d'un projet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			return wrap(CodeError, app.emit("Project", summarize(p), nil, func(tw *tabwriter.Writer) {
				at, _ := p.AppType()
				fmt.Fprintf(tw, "identifiant\t%s\n", p.ID())
				fmt.Fprintf(tw, "host\t%s\n", p.Metadata.Host)
				fmt.Fprintf(tw, "environnement\t%s\n", p.Metadata.Env)
				if p.Spec.Group != "" {
					fmt.Fprintf(tw, "groupe\t%s\n", p.Spec.Group)
				}
				fmt.Fprintf(tw, "type\t%s (version %s)\n", p.Spec.App.Kind, p.Spec.App.Version)
				fmt.Fprintf(tw, "utilisateur\t%s:%s (shell %s)\n", p.Spec.User.Name, p.Spec.User.Group, p.Spec.User.Shell)
				fmt.Fprintf(tw, "accès web\t%s\n", p.Spec.User.WebAccess)
				fmt.Fprintf(tw, "home\t%s (mode %s)\n", p.Spec.Layout.Root, p.Spec.Layout.Mode)
				if at.Docroot != "" {
					fmt.Fprintf(tw, "docroot\t%s\n", p.Spec.Layout.Docroot)
				}
				fmt.Fprintf(tw, "logs\t%s\n", p.Spec.Layout.LogDir)
				for _, d := range p.Spec.Domains {
					fmt.Fprintf(tw, "domaine\t%s (%s)\n", d.Name, orValue(d.Role, "primary"))
				}
				for _, db := range p.Spec.Databases {
					fmt.Fprintf(tw, "base\t%s %s (utilisateur %s)\n", db.Engine, db.Name, db.User)
				}
				for _, pool := range p.Spec.PHP.Pools {
					fmt.Fprintf(tw, "pool php\t%s version %s (%s)\n", pool.Name, pool.Version, app.poolPreset(p, pool))
				}
			}))
		},
	}
}

func newProjectExportCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "export <id>",
		Short: "Écrire le YAML normalisé du projet sur la sortie standard",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			data, err := spec.Encode(p)
			if err != nil {
				return wrap(CodeError, err)
			}
			_, err = app.Out.Write(data)
			return wrap(CodeError, err)
		},
	}
}

func orValue(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// preexistingHome oppose, avant tout dépôt, le refus que le plan du provider
// système opposerait au home d'un compte à créer (D95), ou à son groupe (D107). Sans lui, « site
// create », « site clone » et « project create » déposaient la déclaration, que
// le plan refusait ensuite : elle restait, et arrêtait tout « ogs apply » du parc.
func (a *App) preexistingHome(ctx context.Context, p *model.Project) error {
	prov := a.systemProvider()
	obs, err := prov.Observe(ctx, p)
	if err != nil {
		return wrap(CodeError, err)
	}
	if err := prov.PreexistingHome(p, obs); err != nil {
		return wrap(CodeConflict, err)
	}
	// Le groupe d'un compte à créer, de même (D107).
	if err := prov.PreexistingGroup(p, obs); err != nil {
		return wrap(CodeConflict, err)
	}
	// Et le répertoire de son groupe de projets, à root seul (D135).
	if err := prov.PreexistingGroupDir(p, obs); err != nil {
		return wrap(CodeConflict, err)
	}
	return nil
}
