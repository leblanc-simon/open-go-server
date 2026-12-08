package cli

import (
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/naming"
	"leblanc.io/open-go-server/internal/provider/db"
	"leblanc.io/open-go-server/internal/spec"
	"leblanc.io/open-go-server/internal/validate"
)

// Projets multi-instances (D143) : un même code servi sous plusieurs domaines,
// chaque instance avec son vhost, son certificat, son pool, sa base, son vhost
// AMQP et ses variables.

func newInstanceCommand(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "instance",
		Aliases: []string{"instances"},
		Short:   "Gérer les instances d'un projet multi-instances",
		Long: "Un projet multi-instances sert un même code — un seul répertoire www/ — sous\n" +
			"plusieurs domaines. Chaque instance a son vhost, son certificat, son pool PHP,\n" +
			"sa base, son vhost AMQP et ses variables, que son pool, ses tâches et ses\n" +
			"services reçoivent de /etc/ogs/env/<id>.<instance>.env (D143). Le projet se crée\n" +
			"par « ogs site create --instance ».",
	}
	cmd.AddCommand(newInstanceListCommand(app), newInstanceAddCommand(app), newInstanceRemoveCommand(app))
	return cmd
}

// parseInstanceOption lit « nom » ou « nom=domaine[,domaine…] ».
func parseInstanceOption(raw string) (model.Instance, error) {
	name, domains, _ := strings.Cut(raw, "=")
	inst := model.Instance{Name: strings.TrimSpace(name)}
	if msg := validate.InstanceNameProblem(inst.Name); msg != "" {
		return inst, fmt.Errorf("--instance %q : %s", raw, msg)
	}
	for _, d := range strings.Split(domains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			// NormalizeHost ne sert qu'à éprouver le nom : il retire « www. », et
			// un domaine d'instance se sert tel qu'il est donné.
			if _, err := naming.NormalizeHost(d); err != nil {
				return inst, fmt.Errorf("--instance %q : %v", raw, err)
			}
			inst.Domains = append(inst.Domains, strings.ToLower(strings.TrimSuffix(d, ".")))
		}
	}
	return inst, nil
}

// siteInstances pose les instances d'un site en création : le pool que la
// normalisation a posé sert de modèle — version, preset — à celui de chaque
// instance, puis disparaît, aucun vhost ne l'employant.
func (a *App) siteInstances(p *model.Project, opts siteOptions) error {
	switch {
	case len(opts.aliases) > 0 || len(opts.redirects) > 0:
		return exitf(CodeUsage, "--alias et --redirect ne s'emploient pas avec --instance : "+
			"les domaines d'une instance se donnent par « --instance nom=domaine,alias »")
	case opts.certFile != "" || opts.keyFile != "":
		return exitf(CodeUsage, "--cert et --key ne s'emploient pas avec --instance : "+
			"« ogs cert import <id> --name <id>-<instance> » une fois le site créé")
	}
	if len(p.Spec.PHP.Pools) == 0 {
		return exitf(CodeValidation, "le type %s n'a pas de pool PHP : il n'a pas d'instances", p.Spec.App.Kind)
	}
	template := p.Spec.PHP.Pools[0]
	p.Spec.PHP.Pools = nil
	host := p.PrimaryDomain()
	hostTaken := false
	for _, raw := range opts.instances {
		inst, err := parseInstanceOption(raw)
		if err != nil {
			return exitf(CodeUsage, "%s", err)
		}
		if len(inst.Domains) == 0 {
			if hostTaken {
				return exitf(CodeUsage, "--instance %q : seule une instance peut servir le host %s ; "+
					"donner ses domaines par « %s=domaine »", raw, host, inst.Name)
			}
			inst.Domains, hostTaken = []string{host}, true
		}
		if _, ok := p.InstanceNamed(inst.Name); ok {
			return exitf(CodeUsage, "instance %s donnée deux fois", inst.Name)
		}
		var decl *model.Database
		if opts.database != "" {
			d := db.InstanceDatabase(p, opts.database, inst.Name)
			decl = &d
		}
		p.AddInstance(inst, template, decl)
	}
	if opts.selfSigned {
		for i := range p.Spec.Certificates {
			if p.Spec.Certificates[i].Instance != "" {
				p.Spec.Certificates[i].Challenge = "selfsigned"
			}
		}
	}
	return nil
}

func newInstanceListCommand(app *App) *cobra.Command {
	type row struct {
		Project  string   `json:"project" yaml:"project"`
		Instance string   `json:"instance" yaml:"instance"`
		Domains  []string `json:"domains" yaml:"domains"`
		Pool     string   `json:"pool,omitempty" yaml:"pool,omitempty"`
		Database string   `json:"database,omitempty" yaml:"database,omitempty"`
		AMQP     string   `json:"amqp,omitempty" yaml:"amqp,omitempty"`
		EnvFile  string   `json:"envFile" yaml:"envFile"`
	}
	return &cobra.Command{
		Use:     "list [id...]",
		Aliases: []string{"ls"},
		Short:   "Lister les instances",
		RunE: func(cmd *cobra.Command, args []string) error {
			projects, err := app.targets(args, "")
			if err != nil {
				return err
			}
			var rows []row
			for _, p := range projects {
				for _, inst := range p.Spec.Instances {
					r := row{Project: p.ID(), Instance: inst.Name, Domains: inst.Domains,
						EnvFile: app.Paths.InstanceEnvFile(p.ID(), inst.Name)}
					if pool, ok := p.InstancePool(inst.Name); ok {
						r.Pool = pool.Version
					}
					if d, ok := p.InstanceDatabase(inst.Name); ok {
						r.Database = d.Engine + " " + d.Name
					}
					if a := p.InstanceAMQP(inst.Name); a != nil {
						r.AMQP = a.Vhost
					}
					rows = append(rows, r)
				}
			}
			return wrap(CodeError, app.emit("InstanceList", rows, nil, func(tw *tabwriter.Writer) {
				if len(rows) == 0 {
					fmt.Fprintln(app.Out, "aucune instance déclarée")
					return
				}
				fmt.Fprintln(tw, "PROJET\tINSTANCE\tDOMAINES\tPHP\tBASE\tAMQP")
				for _, r := range rows {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Project, r.Instance,
						strings.Join(r.Domains, ", "), orValue(r.Pool, "-"), orValue(r.Database, "-"), orValue(r.AMQP, "-"))
				}
			}))
		},
	}
}

func newInstanceAddCommand(app *App) *cobra.Command {
	var env []string
	cmd := &cobra.Command{
		Use:   "add <id> <nom> <domaine>...",
		Short: "Ajouter une instance à un projet multi-instances",
		Long: "Déclare l'instance et ce qui la sert : vhost, certificat, pool PHP — de la\n" +
			"version et du preset de la première instance —, base sur le moteur des autres\n" +
			"instances et vhost AMQP si le projet en a. Le premier domaine est le principal.\n" +
			"Les tâches et les services déclarés tournent aussi pour elle, sauf\n" +
			"« perInstance: false ». « ogs apply <id> » crée le tout.",
		Args: cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			if !p.HasInstances() {
				return exitf(CodeUsage, "le projet %s n'est pas multi-instances : ses vhost, pool et base portent "+
					"son nom, que des instances renommeraient — créer le projet par « ogs site create --instance »", p.ID())
			}
			inst, err := parseInstanceOption(args[1] + "=" + strings.Join(args[2:], ","))
			if err != nil {
				return exitf(CodeUsage, "%s", err)
			}
			if _, ok := p.InstanceNamed(inst.Name); ok {
				return exitf(CodeConflict, "l'instance %s est déjà déclarée dans %s", inst.Name, p.ID())
			}
			for _, kv := range env {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return exitf(CodeUsage, "--env %q : attendu NOM=valeur", kv)
				}
				if inst.Env == nil {
					inst.Env = map[string]string{}
				}
				inst.Env[k] = v
			}
			first := p.Spec.Instances[0].Name
			template, ok := p.InstancePool(first)
			if !ok {
				return exitf(CodeValidation, "l'instance %s n'a pas de pool à reprendre", first)
			}
			var decl *model.Database
			if d, ok := p.InstanceDatabase(first); ok {
				x := db.InstanceDatabase(p, d.Engine, inst.Name)
				x.Cluster, x.Privileges, x.Charset, x.Collation = d.Cluster, d.Privileges, d.Charset, d.Collation
				x.Extensions = slices.Clone(d.Extensions)
				decl = &x
			}
			// La méthode de challenge suit celle des autres instances : un projet
			// créé en auto-signé le reste.
			challenge := ""
			for _, c := range p.Spec.Certificates {
				if c.Instance == first {
					challenge = c.Challenge
				}
			}
			p.AddInstance(inst, template, decl)
			for i := range p.Spec.Certificates {
				if p.Spec.Certificates[i].Instance == inst.Name {
					p.Spec.Certificates[i].Challenge = challenge
				}
			}
			if err := app.prepare(p); err != nil {
				return err
			}
			if err := app.checkFleetUniqueness(p); err != nil {
				return err
			}
			if err := app.refuseReservedDBAccounts(p); err != nil {
				return err
			}
			if app.DryRun {
				app.printf("--dry-run : l'instance %s (%s) serait déclarée dans %s\n",
					inst.Name, strings.Join(inst.Domains, ", "), p.ID())
				return nil
			}
			if err := spec.Save(app.Paths.ProjectFile(p.ID()), p); err != nil {
				return wrap(CodeError, err)
			}
			if err := app.openStore(); err == nil {
				_ = app.Audit.Record(p.ID(), "instance/"+inst.Name, "instance.add", "ok", strings.Join(inst.Domains, ","))
			}
			app.printf("✓ instance %s déclarée (%s)\n", inst.Name, strings.Join(inst.Domains, ", "))
			app.printf("\nAppliquer :\n  ogs apply %s\n", p.ID())
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&env, "env", nil, "variable propre à l'instance, NOM=valeur (répétable)")
	return cmd
}

func newInstanceRemoveCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <id> <nom>",
		Short: "Retirer une instance d'un projet multi-instances",
		Long: "Retire l'instance de la déclaration, avec son vhost, son pool, son certificat et\n" +
			"sa base. « ogs apply <id> » retire ensuite du système le vhost, le pool, les\n" +
			"tâches, les services, le vhost AMQP — messages en attente compris — et le\n" +
			"fichier de variables. La base n'est\n" +
			"pas supprimée du serveur, comme sous « ogs db remove » : aucune donnée n'est\n" +
			"détruite. La dernière instance ne se retire pas : « ogs project delete ».",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			if _, ok := p.InstanceNamed(args[1]); !ok {
				return exitf(CodeUsage, "aucune instance %q dans %s (%s)", args[1], p.ID(),
					orValue(strings.Join(p.InstanceNames(), ", "), "aucune instance"))
			}
			if len(p.Spec.Instances) == 1 {
				return exitf(CodeUsage, "%s est la dernière instance de %s : « ogs project delete %s »",
					args[1], p.ID(), p.ID())
			}
			kept, hasDB := p.InstanceDatabase(args[1])
			p.RemoveInstance(args[1])
			if err := app.prepare(p); err != nil {
				return err
			}
			if app.DryRun {
				app.printf("--dry-run : l'instance %s serait retirée de %s\n", args[1], p.ID())
				return nil
			}
			if err := spec.Save(app.Paths.ProjectFile(p.ID()), p); err != nil {
				return wrap(CodeError, err)
			}
			if err := app.openStore(); err == nil {
				_ = app.Audit.Record(p.ID(), "instance/"+args[1], "instance.remove", "ok", "")
			}
			app.printf("✓ instance %s retirée de la déclaration\n", args[1])
			if hasDB {
				app.printf("= la base %s %s reste sur le serveur, avec son compte %s\n", kept.Engine, kept.Name, kept.User)
			}
			app.printf("\nAppliquer :\n  ogs apply %s\n", p.ID())
			return nil
		},
	}
}
