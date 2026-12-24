package migrate

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
)

// Config says which database to migrate and how to sign in to it.
type Config struct {
	Host     string
	Port     uint16
	Database string

	// AdminUser is a superuser, needed only to apply 000_roles.sql. Leave it
	// empty when that file has already been run by hand with psql.
	AdminUser     string
	AdminPassword string

	OwnerPassword string
	// EnginePassword is given to wf_engine when 000_roles.sql creates it. The
	// migration command never signs in with it.
	EnginePassword string
}

// ConfigFromEnv reads the PATCHBAY_DB_* variables listed in the README. It has
// no default for a password, so a real deployment cannot end up with a known one.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		Host:           getenv("PATCHBAY_DB_HOST"),
		Database:       getenv("PATCHBAY_DB_NAME"),
		AdminUser:      getenv("PATCHBAY_DB_ADMIN_USER"),
		AdminPassword:  getenv("PATCHBAY_DB_ADMIN_PASSWORD"),
		OwnerPassword:  getenv("PATCHBAY_DB_OWNER_PASSWORD"),
		EnginePassword: getenv("PATCHBAY_DB_ENGINE_PASSWORD"),
	}
	var errs []error
	required := func(name, value string) {
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is not set", name))
		}
	}
	required("PATCHBAY_DB_HOST", c.Host)
	required("PATCHBAY_DB_NAME", c.Database)
	required("PATCHBAY_DB_OWNER_PASSWORD", c.OwnerPassword)
	if c.AdminUser != "" {
		required("PATCHBAY_DB_ENGINE_PASSWORD", c.EnginePassword)
	}
	port, err := ParsePort(getenv("PATCHBAY_DB_PORT"))
	if err != nil {
		errs = append(errs, fmt.Errorf("PATCHBAY_DB_PORT: %w", err))
	}
	c.Port = port
	return c, errors.Join(errs...)
}

// ParsePort reads a TCP port number.
func ParsePort(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%q is not a port number", s)
	}
	return uint16(n), nil
}

// URL is the connection string for one user and database on the configured
// server. The standard PGSSL* variables still apply.
func (c Config) URL(user, password, database string) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(c.Host, strconv.Itoa(int(c.Port))),
		Path:   "/" + database,
	}
	return u.String()
}
