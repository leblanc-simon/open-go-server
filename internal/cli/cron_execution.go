package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"leblanc.io/open-go-server/internal/model"
	"leblanc.io/open-go-server/internal/provider/cron"
)

// Exécution immédiate et journal d'une tâche planifiée (D142).

// cronStopTimeout borne l'arrêt d'une tâche interrompue : systemd envoie
// SIGTERM, puis SIGKILL passé TimeoutStopSec (90 s par défaut).
const cronStopTimeout = 2 * time.Minute

// cronDeclared dit si le projet déclare la tâche.
// Une tâche d'un projet multi-instances se désigne sous son nom dérivé,
// « <tâche>-<instance> » (D143).
func cronDeclared(p *model.Project, name string) bool {
	for _, c := range p.ExpandedCrons() {
		if c.Name == name {
			return true
		}
	}
	return false
}

func newCronRunCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "run <id> <nom>",
		Short: "Exécuter une tâche immédiatement",
		Long: "Démarre le service systemd de la tâche — celui que lance son timer — et attend\n" +
			"sa fin. La sortie de la tâche va dans son journal, comme sous le timer, et\n" +
			"s'affiche au fil de l'eau ; le code de retour dit son issue. Une tâche déjà en\n" +
			"cours n'est pas relancée (code 7). Interrompue, la tâche est arrêtée avec tout ce\n" +
			"qu'elle a lancé.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[1]
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			if !cronDeclared(p, name) {
				return exitf(CodeUsage, "aucune tâche %q déclarée dans %s", name, p.ID())
			}
			provs, err := app.certProviders()
			if err != nil {
				return err
			}
			defer provs.close()
			ex, err := provs.Cron.PrepareRun(p, name)
			switch {
			case errors.Is(err, cron.ErrUnitAbsent):
				return exitf(CodeDependency, "%v : « ogs apply %s » l'écrit", err, p.ID())
			case errors.Is(err, cron.ErrUnitForeign):
				return wrap(CodeConflict, err)
			case err != nil:
				return wrap(CodeValidation, err)
			}
			if ex.Drift != "" {
				app.warnf("⚠ %s\n", ex.Drift)
			}
			app.printf("démarrage de %s (journal : %s)\n", ex.Unit, ex.Log)
			if app.Exec.Simulated() {
				app.printf("= mode simulé : la tâche n'est pas exécutée\n")
				return nil
			}
			if !cron.SystemdBooted() {
				return exitf(CodeDependency, "systemd n'est pas le gestionnaire du système : "+
					"la tâche %s ne s'exécute que par son unité", name)
			}
			state, err := provs.Cron.ServiceState(ctx, ex.Unit)
			if err != nil {
				return wrap(CodeError, err)
			}
			if cron.Running(state) {
				return exitf(CodeLocked, "la tâche %s est déjà en cours (%s) : « ogs cron logs %s %s -f » la suit",
					name, state, p.ID(), name)
			}
			offset, err := cron.LogSize(ex.Log)
			if err != nil {
				return wrap(CodeError, err)
			}

			// Le journal est suivi pendant l'exécution : la sortie arrive au fil
			// de l'eau, et un dernier vidage suit la fin du service.
			out := newNeutralWriter(app.Out)
			done := make(chan struct{})
			followed := make(chan error, 1)
			go func() {
				followed <- cron.FollowLog(context.WithoutCancel(ctx), ex.Log, offset, out, done)
			}()
			runErr := provs.Cron.StartAndWait(ctx, ex.Unit)
			// Interrompu, le client systemctl meurt, pas le service : il est
			// arrêté, cgroup compris, hors du contexte annulé.
			var stopErr error
			interrupted := ctx.Err() != nil
			if interrupted {
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cronStopTimeout)
				stopErr = provs.Cron.StopRun(stopCtx, ex.Unit)
				cancel()
			}
			close(done)
			followErr := <-followed
			flushErr := out.Flush()

			resource := "cron/" + name
			switch {
			case interrupted && stopErr != nil:
				_ = app.Audit.Record(p.ID(), resource, "cron.run", "échec", "interrompue, arrêt en échec : "+stopErr.Error())
				return exitf(CodeError, "tâche %s interrompue, mais son arrêt a échoué : %v (« systemctl stop %s »)",
					name, stopErr, ex.Unit)
			case interrupted:
				_ = app.Audit.Record(p.ID(), resource, "cron.run", "inachevé", "interrompue à la demande")
				return exitf(CodeCancelled, "tâche %s interrompue à la demande : son unité a été arrêtée", name)
			case runErr != nil:
				result, status := provs.Cron.RunOutcome(context.WithoutCancel(ctx), ex.Unit)
				detail := describeOutcome(result, status)
				if result == "" || result == "success" {
					// systemd ne rapporte aucun échec de la tâche : c'est le
					// démarrage lui-même qui a échoué.
					detail = runErr.Error()
				}
				_ = app.Audit.Record(p.ID(), resource, "cron.run", "échec", detail)
				return exitf(CodeError, "tâche %s en échec (%s) ; « ogs cron logs %s %s » pour son journal",
					name, detail, p.ID(), name)
			}
			_ = app.Audit.Record(p.ID(), resource, "cron.run", "ok", "")
			if followErr != nil || flushErr != nil {
				return exitf(CodePartial, "tâche %s exécutée, mais son journal n'a pas pu être relu : %v",
					name, errors.Join(followErr, flushErr))
			}
			app.printf("✓ tâche %s exécutée\n", name)
			if ex.Drift != "" {
				return exitf(CodePartial, "%s", ex.Drift)
			}
			return nil
		},
	}
}

// describeOutcome met en mots l'issue d'un service que systemd rapporte.
func describeOutcome(result string, status int) string {
	switch result {
	case "":
		return "issue inconnue"
	case "exit-code":
		if status == 1 {
			// flock -n sort aussi en 1 quand le verrou est tenu (R4-20).
			return "code de sortie 1, ou verrou de la tâche tenu par une autre exécution"
		}
		return fmt.Sprintf("code de sortie %d", status)
	case "signal", "core-dump":
		return fmt.Sprintf("tuée par le signal %d", status)
	}
	return result
}

func newCronLogsCommand(app *App) *cobra.Command {
	var (
		follow bool
		lines  int
	)
	cmd := &cobra.Command{
		Use:   "logs <id> <nom>",
		Short: "Consulter le journal d'une tâche",
		Long: "Affiche les dernières lignes du journal de la tâche, où son service écrit sa\n" +
			"sortie et ses erreurs. Sous --follow, suit ce qui s'y ajoute jusqu'à Ctrl-C.\n" +
			"Les caractères de contrôle sont rendus visibles (\\xNN) : le journal est écrit\n" +
			"par le projet.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if lines < 0 {
				return exitf(CodeUsage, "--lines ne peut pas être négatif")
			}
			name := args[1]
			p, err := app.loadProject(args[0])
			if err != nil {
				return err
			}
			if !cronDeclared(p, name) {
				return exitf(CodeUsage, "aucune tâche %q déclarée dans %s (« ogs cron list %s »)", name, p.ID(), p.ID())
			}
			provs, err := app.certProviders()
			if err != nil {
				return err
			}
			defer provs.close()
			path, err := provs.Cron.LogPath(p, name)
			if err != nil {
				return wrap(CodeValidation, err)
			}
			out := newNeutralWriter(app.Out)
			var offset int64
			f, err := cron.OpenLog(path)
			switch {
			case errors.Is(err, iofs.ErrNotExist):
				if !follow {
					return exitf(CodePartial, "aucun journal pour la tâche %s : %s est absent (« ogs apply %s » le crée)",
						name, path, p.ID())
				}
				app.warnf("%s est absent : en attente\n", path)
			case err != nil:
				return wrap(CodeError, err)
			default:
				offset, err = cron.TailLog(f, lines, out)
				_ = f.Close()
				if err != nil {
					return wrap(CodeError, errors.Join(err, out.Flush()))
				}
			}
			if follow {
				err = cron.FollowLog(cmd.Context(), path, offset, out, nil)
			}
			return logsErr(errors.Join(err, out.Flush()))
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "suivre le journal")
	cmd.Flags().IntVarP(&lines, "lines", "n", 50, "nombre de lignes à afficher")
	return cmd
}

// neutralWriter recopie vers le terminal de root un texte écrit par le projet
// en rendant visibles les caractères de contrôle (S1R-18) : une séquence
// d'échappement d'un journal de tâche ne doit ni piloter le terminal ni masquer
// une ligne. Restent tels quels la tabulation, la fin de ligne et le « \r » d'une
// fin de ligne CRLF ; tout autre caractère de contrôle C0 ou C1, DEL, un octet
// qui n'est pas de l'UTF-8 et les contrôles de sens d'écriture deviennent
// « \xNN » ou « \uNNNN ».
type neutralWriter struct {
	w       io.Writer
	pending []byte
}

func newNeutralWriter(w io.Writer) *neutralWriter { return &neutralWriter{w: w} }

func (n *neutralWriter) Write(p []byte) (int, error) {
	data := append(n.pending, p...)
	n.pending = nil
	var b bytes.Buffer
	for len(data) > 0 {
		c := data[0]
		if c == '\r' {
			if len(data) == 1 {
				n.pending = []byte{'\r'}
				break
			}
			if data[1] == '\n' {
				b.WriteString("\r\n")
				data = data[2:]
				continue
			}
		}
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size <= 1 {
			if !utf8.FullRune(data) {
				n.pending = append([]byte(nil), data...)
				break
			}
			fmt.Fprintf(&b, `\x%02x`, c)
			data = data[1:]
			continue
		}
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			fmt.Fprintf(&b, `\x%02x`, r)
		case (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.Write(data[:size])
		}
		data = data[size:]
	}
	if _, err := n.w.Write(b.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush écrit ce qui attendait la suite d'un caractère, rendu visible.
func (n *neutralWriter) Flush() error {
	if len(n.pending) == 0 {
		return nil
	}
	var b bytes.Buffer
	for _, c := range n.pending {
		fmt.Fprintf(&b, `\x%02x`, c)
	}
	n.pending = nil
	_, err := n.w.Write(b.Bytes())
	return err
}
