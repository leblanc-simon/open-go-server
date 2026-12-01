package cron

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"leblanc.io/open-go-server/internal/model"
)

// Ce fichier lit le journal d'une tâche (D142) : « ogs cron logs » et la sortie
// de « ogs cron run ». Le service y écrit par « StandardOutput=append: » ; rien
// ne passe par journald.
//
// Le fichier appartient au compte du projet, dans un répertoire tenu par root
// (D71) : l'utilisateur ne peut ni le remplacer ni le lier ailleurs, mais il en
// fixe le contenu et la taille. La lecture ne suit aucun lien, n'admet qu'un
// fichier ordinaire, et ne remonte jamais au-delà de tailScanLimit pour trouver
// les dernières lignes.

// tailScanLimit borne ce que la recherche des dernières lignes parcourt : un
// journal sans fin de ligne ne fait pas lire à root le fichier entier.
const tailScanLimit = 8 << 20

// followInterval est la période de relecture d'un journal suivi.
var followInterval = 250 * time.Millisecond

// LogPath rend le journal d'une tâche : celui de l'unité écrite s'il y en a
// une, sinon celui de la déclaration.
func (p *Provider) LogPath(proj *model.Project, name string) (string, error) {
	jobs, err := p.jobs(proj)
	if err != nil {
		return "", err
	}
	for _, j := range jobs {
		if j.Name != name {
			continue
		}
		if log := unitLog(filepath.Join(p.Paths.SystemdDir(), ServiceUnit(proj.ID(), name))); log != "" {
			return log, nil
		}
		return j.Log, nil
	}
	return "", fmt.Errorf("aucune tâche %q dans %s", name, proj.ID())
}

// OpenLog ouvre un journal sans suivre de lien ; seul un fichier ordinaire est
// admis. Un journal absent rend une erreur que errors.Is(err, fs.ErrNotExist)
// reconnaît.
func OpenLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s est un lien : il n'est pas suivi", path)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s n'est pas un fichier ordinaire", path)
	}
	return f, nil
}

// LogSize rend la taille d'un journal, 0 s'il est absent.
func LogSize(path string) (int64, error) {
	f, err := OpenLog(path)
	if errors.Is(err, iofs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// TailLog écrit les n dernières lignes du journal ouvert et rend la position
// atteinte, d'où un suivi peut reprendre.
func TailLog(f *os.File, n int, w io.Writer) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	end := info.Size()
	start := tailStart(f, end, n)
	if _, err := io.Copy(w, io.NewSectionReader(f, start, end-start)); err != nil {
		return start, err
	}
	return end, nil
}

// tailStart rend le début des n dernières lignes de [0, end). Une fin de ligne
// finale ne compte pas pour une ligne vide.
func tailStart(f io.ReaderAt, end int64, n int) int64 {
	if n <= 0 || end == 0 {
		return end
	}
	buf := make([]byte, 64<<10)
	pos, count := end, 0
	for pos > 0 {
		size := int64(len(buf))
		if size > pos {
			size = pos
		}
		pos -= size
		if _, err := f.ReadAt(buf[:size], pos); err != nil && !errors.Is(err, io.EOF) {
			return pos + size
		}
		for i := size - 1; i >= 0; i-- {
			if buf[i] != '\n' || pos+i == end-1 {
				continue
			}
			count++
			if count == n {
				return pos + i + 1
			}
		}
		if end-pos >= tailScanLimit {
			return pos
		}
	}
	return 0
}

// FollowLog recopie dans w ce qui s'ajoute au journal à partir de offset,
// jusqu'à l'annulation de ctx, ou jusqu'à la fermeture de done, après un
// dernier vidage. Une troncature reprend au début du fichier ; une rotation
// (renommage, puis fichier neuf) achève l'ancien avant de passer au nouveau. Un
// journal encore absent est attendu.
func FollowLog(ctx context.Context, path string, offset int64, w io.Writer, done <-chan struct{}) error {
	var f *os.File
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	// drain recopie de la position courante à la fin du fichier ouvert.
	drain := func() error {
		if f == nil {
			return nil
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Size() < offset {
			offset = 0
		}
		if info.Size() == offset {
			return nil
		}
		copied, err := io.Copy(w, io.NewSectionReader(f, offset, info.Size()-offset))
		offset += copied
		return err
	}
	// reopen passe au fichier qui porte désormais le nom, s'il a changé.
	reopen := func() error {
		current, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		if f != nil {
			info, err := f.Stat()
			if err == nil && os.SameFile(info, current) {
				return nil
			}
			if err := drain(); err != nil {
				return err
			}
			_ = f.Close()
			f, offset = nil, 0
		}
		next, err := OpenLog(path)
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		f = next
		return nil
	}
	ticker := time.NewTicker(followInterval)
	defer ticker.Stop()
	for {
		if err := reopen(); err != nil {
			return err
		}
		if err := drain(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			if err := reopen(); err != nil {
				return err
			}
			return drain()
		case <-ticker.C:
		}
	}
}
