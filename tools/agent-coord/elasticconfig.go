package main

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ElasticConfig holds the elastic-lease settings: DefaultElasticConfig
// overlaid with ConfigFile. Every value is checked; a bad one keeps its
// default and is listed in Errors (shown by status, logged once per load).
type ElasticConfig struct {
	// Weight of a project not named under [projects.NAME].
	DefaultWeight float64
	// Least time between two changes of one lease's size (preemption excepted).
	ResizeInterval float64
	// An elastic lease using under IdleFraction of its grant for IdleAfter
	// seconds is offered down to max(MIN, ceil(peak use / IdleTargetUse)).
	IdleFraction  float64
	IdleAfter     float64
	IdleTargetUse float64
	// It grows (toward MAX) while using at least GrowDemand of its grant,
	// nothing waits for cores, and GrowMargin cores stay free beyond its
	// project's share.
	GrowDemand float64
	GrowMargin float64

	Projects map[string]float64 // [projects.NAME] weight
	Errors   []string
}

func DefaultElasticConfig() *ElasticConfig {
	return &ElasticConfig{DefaultWeight: 1, ResizeInterval: 60, IdleFraction: 0.5, IdleAfter: 120,
		IdleTargetUse: 0.7, GrowDemand: 0.75, GrowMargin: 1, Projects: map[string]float64{}}
}

// configSetting is one setting's allowed range (low exclusive when openLow).
type configSetting struct {
	low, high float64
	openLow   bool
	field     func(*ElasticConfig) *float64
}

var configSettings = map[string]configSetting{
	"default_weight":  {0, 1000, true, func(c *ElasticConfig) *float64 { return &c.DefaultWeight }},
	"resize_interval": {0, 3600, false, func(c *ElasticConfig) *float64 { return &c.ResizeInterval }},
	"idle_fraction":   {0, 1, false, func(c *ElasticConfig) *float64 { return &c.IdleFraction }},
	"idle_after":      {0, 86400, false, func(c *ElasticConfig) *float64 { return &c.IdleAfter }},
	"idle_target_use": {0, 1, true, func(c *ElasticConfig) *float64 { return &c.IdleTargetUse }},
	"grow_demand":     {0, 1, true, func(c *ElasticConfig) *float64 { return &c.GrowDemand }},
	"grow_margin":     {0, 64, false, func(c *ElasticConfig) *float64 { return &c.GrowMargin }},
}

func configNumber(v any, s configSetting) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsInf(f, 0) || math.IsNaN(f) || f > s.high || f < s.low || (s.openLow && f <= s.low) {
		return 0, false
	}
	return f, true
}

func configRepr(v any) string {
	switch x := v.(type) {
	case string:
		return quoteText(x)
	case float64:
		return g(x)
	case bool:
		return valueText(x)
	case map[string]any:
		return "a table"
	}
	return fmt.Sprint(v)
}

// loadConfig is DefaultElasticConfig overlaid with the file at path, if
// any. Never fails: a bad file or value keeps the defaults.
func loadConfig(path string) *ElasticConfig {
	config := DefaultElasticConfig()
	if path == "" {
		return config
	}
	text, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return config
	}
	var data map[string]any
	if err == nil {
		data, err = parseTOML(string(text))
	}
	if err != nil {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: %v; using defaults", path, err))
		return config
	}
	for _, key := range sortedKeys(data) {
		value := data[key]
		if key == "projects" {
			continue
		}
		setting, known := configSettings[key]
		if !known {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting %s", path, key))
			continue
		}
		number, ok := configNumber(value, setting)
		if !ok {
			bound := "at least"
			if setting.openLow {
				bound = "above"
			}
			def := *setting.field(DefaultElasticConfig())
			config.Errors = append(config.Errors, fmt.Sprintf("%s: %s = %s is not a number %s %s and at most %s; using %s",
				path, key, configRepr(value), bound, g(setting.low), g(setting.high), g(def)))
			continue
		}
		*setting.field(config) = number
	}
	if raw, ok := data["projects"]; ok {
		projects, isTable := raw.(map[string]any)
		if !isTable {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: projects must be a table ([projects.NAME]); ignored", path))
		}
		for _, name := range sortedKeys(projects) {
			entry, _ := projects[name].(map[string]any)
			weight, ok := configNumber(entry["weight"], configSetting{low: 0, high: 1000, openLow: true})
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf(
					"%s: projects.%s needs weight = a number above 0 and at most 1000; ignored", path, name))
				continue
			}
			config.Projects[name] = weight
		}
	}
	return config
}

// reloadConfig re-reads the configuration when its file changed (or
// appeared or went away), and logs what was wrong with it, once per load.
func (c *Coordinator) reloadConfig() {
	if c.configFile == "" {
		return
	}
	var mtime time.Time
	if st, err := os.Stat(c.configFile); err == nil {
		mtime = st.ModTime()
	}
	if c.configLoaded && mtime.Equal(c.configMtime) {
		return
	}
	c.configLoaded, c.configMtime = true, mtime
	c.config = loadConfig(c.configFile)
	for _, e := range c.config.Errors {
		c.stderr("agent-coord: config %s", e)
	}
}

// parseTOML reads the subset of TOML the configuration uses: comments,
// [table] and [dotted.table] headers, and key = value lines whose value is a
// number, a boolean or a string. Anything else is an error.
func parseTOML(text string) (map[string]any, error) {
	root := map[string]any{}
	current := root
	defined := map[string]bool{}
	for n, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(raw, "\r")))
		if line == "" {
			continue
		}
		bad := func(what string) error { return fmt.Errorf("line %d: %s", n+1, what) }
		for _, r := range line {
			if r < 0x20 && r != '\t' || r == 0x7f {
				return nil, bad("control character")
			}
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") || !strings.HasSuffix(line, "]") {
				return nil, bad("invalid table header")
			}
			path, err := tomlKeys(line[1 : len(line)-1])
			if err != nil {
				return nil, bad(err.Error())
			}
			name := strings.Join(path, "\x00")
			if defined[name] {
				return nil, bad("table defined twice")
			}
			defined[name] = true
			table, err := tomlTable(root, path)
			if err != nil {
				return nil, bad(err.Error())
			}
			current = table
			continue
		}
		keyText, valueText, ok := strings.Cut(line, "=")
		if !ok {
			return nil, bad("expected key = value")
		}
		path, err := tomlKeys(keyText)
		if err != nil {
			return nil, bad(err.Error())
		}
		value, err := tomlValue(strings.TrimSpace(valueText))
		if err != nil {
			return nil, bad(err.Error())
		}
		table, err := tomlTable(current, path[:len(path)-1])
		if err != nil {
			return nil, bad(err.Error())
		}
		key := path[len(path)-1]
		if _, dup := table[key]; dup {
			return nil, bad("duplicate key " + key)
		}
		table[key] = value
	}
	return root, nil
}

func stripTOMLComment(line string) string {
	var quote rune
	for i, r := range line {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '#':
			return line[:i]
		}
	}
	return line
}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlKeys(text string) ([]string, error) {
	var keys []string
	for _, part := range strings.Split(text, ".") {
		part = strings.TrimSpace(part)
		if len(part) >= 2 && (part[0] == '"' && part[len(part)-1] == '"' || part[0] == '\'' && part[len(part)-1] == '\'') {
			part = part[1 : len(part)-1]
		} else if !bareKey.MatchString(part) {
			return nil, fmt.Errorf("invalid key %q", part)
		}
		keys = append(keys, part)
	}
	return keys, nil
}

func tomlTable(root map[string]any, path []string) (map[string]any, error) {
	table := root
	for _, key := range path {
		next, ok := table[key]
		if !ok {
			created := map[string]any{}
			table[key] = created
			table = created
			continue
		}
		if table, ok = next.(map[string]any); !ok {
			return nil, fmt.Errorf("%s is not a table", key)
		}
	}
	return table, nil
}

var tomlNumber = regexp.MustCompile(`^[+-]?(\d[\d_]*)(\.\d[\d_]*)?([eE][+-]?\d+)?$`)

func tomlValue(text string) (any, error) {
	switch {
	case text == "true":
		return true, nil
	case text == "false":
		return false, nil
	case len(text) >= 2 && text[0] == '\'' && text[len(text)-1] == '\'':
		return text[1 : len(text)-1], nil
	case len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"':
		s, err := strconv.Unquote(text)
		if err != nil {
			return nil, fmt.Errorf("invalid string %s", text)
		}
		return s, nil
	case tomlNumber.MatchString(text):
		f, err := strconv.ParseFloat(strings.ReplaceAll(text, "_", ""), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid number %s", text)
		}
		return f, nil
	}
	return nil, fmt.Errorf("invalid value %q", text)
}
