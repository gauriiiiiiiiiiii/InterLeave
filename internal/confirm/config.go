// Package confirm proves races: it replays two requests, forces the order of
// events that should go wrong, and checks a business rule afterwards.
package confirm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the content of interleave.yaml.
type Config struct {
	Target          string        `yaml:"target"`       // base URL of the app
	DatabaseURL     string        `yaml:"database_url"` // Postgres itself, not the proxy
	ControlURL      string        `yaml:"control_url"`  // control API of the proxy
	Seed            string        `yaml:"seed"`         // SQL file that resets the data, relative to the config
	RequestIDHeader string        `yaml:"request_id_header"`
	Runs            int           `yaml:"runs"`
	Timeout         time.Duration `yaml:"timeout"` // for each wait
	Scenarios       []Scenario    `yaml:"scenarios"`

	seedSQL string
}

// Scenario is a pair of requests that should not break a rule.
type Scenario struct {
	Name string `yaml:"name"`
	// Endpoint is the route tag of request A, if it differs from its path.
	Endpoint string `yaml:"endpoint"`
	// Finding is the ID of the finding to confirm. It is required if the
	// endpoint has several, because an invariant only fits one of them.
	Finding  string   `yaml:"finding"`
	RequestA Request  `yaml:"request_a"`
	RequestB *Request `yaml:"request_b"` // the same as A if missing
	// PauseAfter is the statement of request A to pause after. Without it, the
	// finding says where to pause.
	PauseAfter string `yaml:"pause_after"`
	// Invariant is a query that returns true as long as the rule holds.
	Invariant string `yaml:"invariant"`
}

type Request struct {
	Method  string            `yaml:"method"`
	Path    string            `yaml:"path"`
	Headers map[string]string `yaml:"headers"`
	Body    any               `yaml:"body"` // sent as JSON, or as is if it is a string
}

// Load reads and checks a config file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{RequestIDHeader: "X-Request-ID", Runs: 5, Timeout: 5 * time.Second}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	for _, s := range []*string{&cfg.Target, &cfg.DatabaseURL, &cfg.ControlURL} {
		*s = expandEnv(*s)
	}
	if err := cfg.check(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Seed != "" {
		if !filepath.IsAbs(cfg.Seed) {
			cfg.Seed = filepath.Join(filepath.Dir(path), cfg.Seed)
		}
		seed, err := os.ReadFile(cfg.Seed)
		if err != nil {
			return Config{}, err
		}
		cfg.seedSQL = string(seed)
	}
	return cfg, nil
}

func (c *Config) check() error {
	var errs []error
	require := func(value, name string) {
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is missing", name))
		}
	}
	require(c.Target, "target")
	require(c.DatabaseURL, "database_url")
	require(c.ControlURL, "control_url")
	if c.Runs < 1 || c.Timeout <= 0 || c.Timeout > 30*time.Second {
		errs = append(errs, errors.New("runs must be at least 1, and timeout between 0 and 30s"))
	}
	if len(c.Scenarios) == 0 {
		errs = append(errs, errors.New("scenarios is empty"))
	}
	for i := range c.Scenarios {
		s := &c.Scenarios[i]
		where := fmt.Sprintf("scenario %d (%s): ", i+1, s.Name)
		require(s.Name, where+"name")
		require(s.RequestA.Path, where+"request_a.path")
		require(s.Invariant, where+"invariant")
		if s.RequestB == nil {
			s.RequestB = &s.RequestA
		}
		require(s.RequestB.Path, where+"request_b.path")
		if s.Endpoint == "" {
			s.Endpoint, _, _ = strings.Cut(s.RequestA.Path, "?")
		}
	}
	return errors.Join(errs...)
}

var envPattern = regexp.MustCompile(`\$\{(\w+)(?::-([^}]*))?\}`)

// expandEnv replaces ${NAME} and ${NAME:-default}, so that passwords can stay
// out of the file. A plain $ is left alone.
func expandEnv(s string) string {
	return envPattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := envPattern.FindStringSubmatch(match)
		if v := os.Getenv(parts[1]); v != "" {
			return v
		}
		return parts[2]
	})
}
