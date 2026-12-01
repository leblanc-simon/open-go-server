package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// D142 : « cron run » passe par l'unité de la tâche, « cron logs » lit son
// journal.

func TestCronLogsLitLeJournalDeLaTache(t *testing.T) {
	h := newHarness(t)
	h.mustRun("init")
	h.mustRun("project", "create", "shop.fr", "--kind", "static")
	h.mustRun("cron", "add", "shopfr", "purge", "--schedule", "0 4 * * *", "--command", "/bin/true")

	// Avant l'apply, ni unité ni journal.
	if out, code := h.run("cron", "logs", "shopfr", "purge"); code != CodePartial || !strings.Contains(out, "ogs apply shopfr") {
		t.Errorf("journal absent : code %d, attendu %d :\n%s", code, CodePartial, out)
	}
	if out, code := h.run("cron", "run", "shopfr", "purge"); code != CodeDependency || !strings.Contains(out, "unité absente") {
		t.Errorf("unité absente : code %d, attendu %d :\n%s", code, CodeDependency, out)
	}
	h.mustRunPartial("apply", "shopfr", "--yes")

	log := h.path("var", "log", "ogs-projects", "shopfr", "cron-purge.log")
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("un\ndeux\n\x1b]0;titre\x07trois\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	out := h.mustRun("cron", "logs", "shopfr", "purge", "-n", "2", "-q")
	if out != "deux\n\\x1b]0;titre\\x07trois\n" {
		t.Errorf("deux dernières lignes, contrôles rendus visibles : %q", out)
	}
	if out, code := h.run("cron", "logs", "shopfr", "autre"); code != CodeUsage {
		t.Errorf("tâche inconnue : code %d :\n%s", code, out)
	}
	if out, code := h.run("cron", "logs", "shopfr", "purge", "-n", "-1"); code != CodeUsage {
		t.Errorf("-n négatif : code %d :\n%s", code, out)
	}

	out = h.mustRun("cron", "run", "shopfr", "purge")
	if !strings.Contains(out, "ogs-shopfr-cron-purge.service") || !strings.Contains(out, "mode simulé") {
		t.Errorf("cron run nomme l'unité qu'il démarre :\n%s", out)
	}
}

func TestNeutralWriterRendLesControlesVisibles(t *testing.T) {
	cas := []struct{ in, want string }{
		{"texte\tsimple\n", "texte\tsimple\n"},
		{"accentué é\n", "accentué é\n"},
		{"\x1b[2J", `\x1b[2J`},
		{"ligne\r\n", "ligne\r\n"},
		{"cache\rvisible", `cache\x0dvisible`},
		{"\x7f\u009b", `\x7f\x9b`},
		{"\xff\xfe", `\xff\xfe`},
		{"a\u202eb", `a\u202eb`},
	}
	for _, c := range cas {
		// Octet par octet : une séquence coupée entre deux écritures se lit
		// comme d'un seul tenant.
		var b bytes.Buffer
		w := newNeutralWriter(&b)
		for i := 0; i < len(c.in); i++ {
			if _, err := w.Write([]byte{c.in[i]}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if b.String() != c.want {
			t.Errorf("%q : %q, attendu %q", c.in, b.String(), c.want)
		}
	}
	// Un caractère incomplet en fin de flux est rendu par Flush.
	var b bytes.Buffer
	w := newNeutralWriter(&b)
	_, _ = w.Write([]byte("é")[:1])
	_ = w.Flush()
	if b.String() != `\xc3` {
		t.Errorf("caractère incomplet : %q", b.String())
	}
}
