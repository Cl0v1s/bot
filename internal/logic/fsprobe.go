package logic

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ichiban/prolog/engine"
)

// Extension « fichiers » (déclarée dans ext_fs.pl, état par état) : la valeur
// n'est pas stockée mais MESURÉE par Prolog, à chaque évaluation, par un
// provider Go (prédicat natif fs_probe/3).
// L'identifiant de l'entité est un chemin absolu (« ~ » accepté).
//
//	exists    le chemin existe
//	is_dir    c'est un répertoire
//	readable  le processus peut le lire (test d'accès OS)
//	writable  le processus peut y écrire (test d'accès OS, sans rien écrire)
//	listed    le répertoire a pu être listé (le contenu est alors disponible,
//	          voir Engine.Probe)
//
// Ces providers sont en lecture seule. DÉBRANCHÉ pour le moment : la gestion
// des droits d'accès (répertoires accordés, chemins protégés). Sans FSGuard
// configuré, tout chemin absolu est mesuré directement. Avec un FSGuard
// (WithFSGuard), un chemin refusé donne unknown — on ne peut pas vérifier.

// FSGuard : contrôle d'accès optionnel des providers. Retourne le chemin
// canonique, ou une erreur si le chemin est refusé. nil = pas de contrôle.
type FSGuard func(path string) (string, error)

// Option configure un Engine.
type Option func(*Engine)

// WithFSGuard place les providers fichiers derrière guard (non utilisé pour le
// moment, voir ci-dessus).
func WithFSGuard(guard FSGuard) Option { return func(e *Engine) { e.fs.guard = guard } }

// maxListing : entrées conservées d'un listing.
const maxListing = 200

// maxRead : octets lus au plus d'un fichier (état « read »).
const maxRead = 64 << 10

// fileContent : dernier contenu lu pour un chemin (état « read »).
type fileContent struct {
	data      string
	size      int64
	truncated bool
	binary    bool
}

type fsProbe struct {
	guard FSGuard

	mu       sync.Mutex // indépendant de Engine.mu : fs_probe s'exécute pendant une requête
	notes    map[string]string
	listings map[string][]string
	contents map[string]fileContent
}

// note mémorise pourquoi une sonde n'a pas pu conclure (chemin, état).
func (f *fsProbe) note(key, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notes == nil {
		f.notes = map[string]string{}
	}
	if msg == "" {
		delete(f.notes, key)
	} else {
		f.notes[key] = msg
	}
}

func (f *fsProbe) lastNote(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notes[key]
}

// fsProbes : LA liste des états mesurables par l'extension fichiers, avec leur
// mesure. Une seule source : un état absent de cette table n'est pas géré (le
// prédicat fs_probe/3 échoue, la condition retombe sur les faits enregistrés).
// path est déjà absolu, et passé au garde-fou s'il y en a un.
var fsProbes = map[string]func(f *fsProbe, key, abs string) Value{
	"exists": func(f *fsProbe, key, abs string) Value {
		_, err := os.Stat(abs)
		return statValue(f, key, err, true)
	},
	"is_dir": func(f *fsProbe, key, abs string) Value {
		fi, err := os.Stat(abs)
		if err != nil {
			return statValue(f, key, err, false)
		}
		return boolValue(fi.IsDir())
	},
	"is_file": func(f *fsProbe, key, abs string) Value {
		fi, err := os.Stat(abs)
		if err != nil {
			return statValue(f, key, err, false)
		}
		return boolValue(fi.Mode().IsRegular())
	},
	"readable": func(f *fsProbe, key, abs string) Value { return boolValue(accessOK(abs, 4)) },
	"writable": func(f *fsProbe, key, abs string) Value { return boolValue(accessOK(abs, 2)) },
	// read : lit le fichier (au plus maxRead octets) ; le contenu est gardé côté
	// Go (jamais dans Prolog) et ne sort que par Engine.Probe, derrière le
	// filtre structurel may_reveal/2.
	"read": func(f *fsProbe, key, abs string) Value {
		fi, err := os.Stat(abs)
		if err != nil {
			return statValue(f, key, err, false)
		}
		if !fi.Mode().IsRegular() {
			f.note(key, "not a regular file")
			return False
		}
		fh, err := os.Open(abs)
		if err != nil {
			f.note(key, err.Error())
			return False
		}
		defer fh.Close()
		data, err := io.ReadAll(io.LimitReader(fh, maxRead+1))
		if err != nil {
			f.note(key, err.Error())
			return False
		}
		c := fileContent{size: fi.Size()}
		if len(data) > maxRead {
			data, c.truncated = data[:maxRead], true
		}
		if c.truncated {
			// coupure possible au milieu d'un caractère : on recule d'au plus
			// 3 octets pour retrouver une limite de caractère.
			for i := 0; i < utf8.UTFMax-1 && !utf8.Valid(data); i++ {
				data = data[:len(data)-1]
			}
		}
		if bytesContainNUL(data) || !utf8.Valid(data) {
			c.binary = true
		}
		if !c.binary {
			c.data = string(data)
		}
		f.mu.Lock()
		if f.contents == nil || len(f.contents) >= 16 {
			f.contents = map[string]fileContent{}
		}
		f.contents[abs] = c
		f.mu.Unlock()
		return True
	},
	"listed": func(f *fsProbe, key, abs string) Value {
		ents, err := os.ReadDir(abs)
		f.mu.Lock()
		if f.listings == nil {
			f.listings = map[string][]string{}
		}
		delete(f.listings, abs)
		f.mu.Unlock()
		if err != nil {
			f.note(key, err.Error())
			return False
		}
		names := make([]string, 0, len(ents))
		for _, en := range ents {
			n := en.Name()
			if en.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		sort.Strings(names)
		f.mu.Lock()
		f.listings[abs] = names
		f.mu.Unlock()
		return True
	},
}

// measure évalue un état pour un chemin. handled=false : état non géré par
// cette extension.
func (f *fsProbe) measure(state, path string) (v Value, handled bool) {
	fn, ok := fsProbes[state]
	if !ok {
		return Unknown, false
	}
	key := state + "\x00" + path
	f.note(key, "")
	if !filepath.IsAbs(path) {
		f.note(key, "file path must be absolute")
		return Unknown, true
	}
	abs := filepath.Clean(path)
	if f.guard != nil {
		var gerr error
		if abs, gerr = f.guard(path); gerr != nil {
			f.note(key, "cannot verify: "+gerr.Error())
			return Unknown, true
		}
	}
	return fn(f, key, abs), true
}

func bytesContainNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

func boolValue(b bool) Value {
	if b {
		return True
	}
	return False
}

// statValue : err == nil → ok ; inexistant → false ; autre erreur → unknown.
func statValue(f *fsProbe, key string, err error, okWhenNil bool) Value {
	switch {
	case err == nil:
		return boolValue(okWhenNil)
	case os.IsNotExist(err):
		return False
	default:
		f.note(key, err.Error())
		return Unknown
	}
}

// listing retourne le dernier listing mesuré pour path (déjà canonique côté
// guard) : les noms triés, répertoires suffixés par « / ».
func (f *fsProbe) listing(path string) ([]string, bool) {
	abs := filepath.Clean(path)
	if f.guard != nil {
		if a, err := f.guard(path); err == nil {
			abs = a
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.listings[abs]
	return l, ok
}

// content retourne le dernier contenu mesuré pour path.
func (f *fsProbe) content(path string) (fileContent, bool) {
	abs := filepath.Clean(path)
	if f.guard != nil {
		if a, err := f.guard(path); err == nil {
			abs = a
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.contents[abs]
	return c, ok
}

// register branche fs_probe/3 sur l'interpréteur : fs_probe(+State, +Path, -Value).
func (e *Engine) registerFS() {
	e.p.Register3(engine.NewAtom("fs_probe"), func(vm *engine.VM, state, path, val engine.Term, k engine.Cont, env *engine.Env) *engine.Promise {
		st, ok1 := env.Resolve(state).(engine.Atom)
		pa, ok2 := env.Resolve(path).(engine.Atom)
		if !ok1 || !ok2 {
			return engine.Bool(false)
		}
		v, handled := e.fs.measure(st.String(), pa.String())
		if !handled { // état inconnu de l'extension : le fait enregistré vaut
			return engine.Bool(false)
		}
		return engine.Unify(vm, val, engine.NewAtom(string(v)), k, env)
	})
}

// normPath : un identifiant qui est un chemin (absolu ou « ~ ») garde sa casse
// (le disque la distingue) ; « ~ » est développé.
func normPath(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "~" || strings.HasPrefix(s, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			s = filepath.Join(h, strings.TrimPrefix(s, "~"))
		}
	}
	if !filepath.IsAbs(s) {
		return "", false
	}
	return filepath.Clean(s), true
}

// ProbeResult : résultat d'une mesure à la demande.
type ProbeResult struct {
	ID, State string
	Value     Value
	Note      string   // pourquoi inconcluant / détail d'une erreur
	Entries   []string // état « listed » : contenu du répertoire
	Truncated int      // entrées omises au-delà de maxListing

	// État « read » : contenu du fichier (texte) ou, à défaut, pourquoi il
	// n'est pas montré.
	Content     string
	ContentNote string
}

// Probe évalue maintenant « id est dans l'état state » : les providers sont
// relancés (et, pour « listed », le contenu est rendu), sinon c'est la valeur
// enregistrée (true / false / unknown).
func (e *Engine) Probe(id, state string) ProbeResult {
	en, err := parseEntity(id)
	state = Norm(state)
	if err != nil {
		return ProbeResult{ID: strings.TrimSpace(id), State: state, Value: Unknown, Note: err.Error()}
	}
	r := ProbeResult{ID: en.canon(), State: state, Value: Unknown}
	e.mu.Lock()
	var m struct{ V string }
	if e.qs(`cond_value(status(`+en.tmpl()+`, ?), V).`, en.name, state).Scan(&m) == nil {
		r.Value = Value(m.V)
	}
	e.emit()
	e.mu.Unlock()
	if en.typ != "file" {
		return r
	}
	r.Note = e.fs.lastNote(state + "\x00" + en.name)
	if state == "read" && r.Value == True {
		if c, ok := e.fs.content(en.name); ok {
			r.Content = c.data
			switch {
			case c.binary:
				r.ContentNote = fmt.Sprintf("binary file (%d bytes): content not shown", c.size)
			case c.truncated:
				r.ContentNote = fmt.Sprintf("truncated: first %d of %d bytes", len(c.data), c.size)
			default:
				r.ContentNote = fmt.Sprintf("%d bytes", c.size)
			}
		}
	}
	if state == "listed" && r.Value == True {
		if l, ok := e.fs.listing(en.name); ok {
			if len(l) > maxListing {
				r.Truncated = len(l) - maxListing
				l = l[:maxListing]
			}
			r.Entries = l
		}
	}
	return r
}
