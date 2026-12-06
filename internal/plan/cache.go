package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
)

// Cache des plans de skills : la conversion (appel LLM) est la partie lente,
// et une skill change rarement. La clé couvre tout ce dont le plan dépend :
// le prompt du convertisseur, la skill (nom + texte) et la liste d'outils.
// Seul le plan converti est mis en cache (jamais ses vérifications : les
// faits du monde réel sont toujours mesurés à neuf). Persistant si
// Config.CacheFile est renseigné ; seuls les plans validés sans blocage y
// entrent, et une entrée devenue bloquante est supprimée.

func cacheKey(kind, title, source, toolList string) string {
	h := sha256.New()
	for _, part := range []string{converterSystem, kind, title, source, toolList} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// cacheLoad lit le fichier au premier usage. Verrou m.mu pris par l'appelant.
func (m *Manager) cacheLoad() {
	if m.cache != nil {
		return
	}
	m.cache = map[string]Spec{}
	if m.cfg.CacheFile == "" {
		return
	}
	if data, err := os.ReadFile(m.cfg.CacheFile); err == nil {
		_ = json.Unmarshal(data, &m.cache) // fichier illisible : cache vide
	}
}

func (m *Manager) cacheSave() {
	if m.cfg.CacheFile == "" {
		return
	}
	data, err := json.MarshalIndent(m.cache, "", " ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(m.cfg.CacheFile), 0o755)
	tmp := m.cfg.CacheFile + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, m.cfg.CacheFile)
	}
}

func (m *Manager) cacheGet(key string) (Spec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheLoad()
	s, ok := m.cache[key]
	return s, ok
}

func (m *Manager) cachePut(key string, s Spec) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheLoad()
	m.cache[key] = s
	m.cacheSave()
}

func (m *Manager) cacheDelete(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheLoad()
	delete(m.cache, key)
	m.cacheSave()
}

// CacheSize : nombre de plans en cache.
func (m *Manager) CacheSize() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheLoad()
	return len(m.cache)
}

// ClearCache vide le cache (mémoire et fichier) ; retourne le nombre de plans
// supprimés. Le plan actif n'est pas touché.
func (m *Manager) ClearCache() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheLoad()
	n := len(m.cache)
	m.cache = map[string]Spec{}
	if m.cfg.CacheFile != "" {
		_ = os.Remove(m.cfg.CacheFile)
	}
	return n
}
