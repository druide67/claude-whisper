package multi

import "hash/fnv"

// autoWords are the stems of generated session names: short, ASCII, neutral,
// easy to read back in a banner and to type after `-s`.
var autoWords = []string{
	"aulne", "bouleau", "cedre", "charme", "chene", "cypres", "erable", "frene",
	"hetre", "houx", "if", "meleze", "noyer", "olivier", "orme", "peuplier",
	"pin", "platane", "saule", "sapin", "sureau", "tilleul", "tremble", "buis",
	"agate", "ambre", "basalte", "calcite", "corail", "cuivre", "granit", "jade",
	"jaspe", "marbre", "nacre", "onyx", "opale", "quartz", "rubis", "silex",
	"topaze", "zinc", "argile", "craie", "ardoise", "gres", "mica", "talc",
	"alouette", "bruant", "chouette", "corneille", "faucon", "fauvette", "geai", "grive",
	"heron", "huppe", "loriot", "martinet", "merle", "mesange", "milan", "moineau",
	"pinson", "pivert", "rouge", "sitelle", "verdier", "colibri", "cygne", "aigle",
	"anis", "basilic", "cumin", "fenouil", "laurier", "menthe", "persil", "sauge",
	"thym", "romarin", "safran", "vanille", "poivre", "cannelle", "muscade", "cerfeuil",
	"aube", "bise", "brume", "givre", "grele", "neige", "orage", "pluie",
	"rosee", "zephyr", "mistral", "foehn", "embrun", "ressac", "maree", "houle",
	"ruisseau", "torrent", "estuaire", "lagune", "falaise", "vallon", "plateau", "colline",
}

// autoName gives sid a stable name, unique among the names this peer currently
// remembers: the hash picks a stem, a collision moves to the next one.
func (s *State) autoName(sid string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	start := int(h.Sum32() % uint32(len(autoWords)))
	taken := map[string]bool{}
	for other, e := range s.Sessions {
		if other != sid && e.Auto != "" {
			taken[e.Auto] = true
		}
	}
	for name, n := range s.Names {
		if n != nil && n.SID != sid {
			taken[name] = true
		}
	}
	for i := 0; i < len(autoWords); i++ {
		if name := "~" + autoWords[(start+i)%len(autoWords)]; !taken[name] {
			return name
		}
	}
	return "~" + sid[:min(8, len(sid))]
}

// NameSeen is the last session that carried a name, and when.
type NameSeen struct {
	SID string `json:"sid"`
	At  int64  `json:"at"`
}

// remember records that sid carries name now.
func (s *State) remember(name, sid string, now int64) {
	if name == "" {
		return
	}
	if s.Names == nil {
		s.Names = map[string]*NameSeen{}
	}
	s.Names[name] = &NameSeen{SID: sid, At: now}
}

// PruneNames forgets names nobody has carried since cutoff.
func (s *State) PruneNames(cutoff int64) {
	for name, n := range s.Names {
		if n == nil || n.At < cutoff {
			delete(s.Names, name)
		}
	}
}

// NameOf is the name a session answers to: its title, else its generated name.
func (e *Session) NameOf() string {
	if e.Title != "" {
		return e.Title
	}
	return e.Auto
}

// Carries reports whether the session answers to name, by title or generated name.
func (e *Session) Carries(name string) bool {
	return name != "" && (e.Title == name || e.Auto == name)
}
