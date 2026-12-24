package migrate

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
)

// EngineUser is the role that the running engine signs in as (D11).
const EngineUser = "wf_engine"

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

// ConfigFromEnv reads the PATCHBAY_DB_* variables listed in the README, for the
// migration command. It has no default for a password, so a real deployment cannot end
// up with a known one.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	required := []string{"PATCHBAY_DB_OWNER_PASSWORD"}
	if getenv("PATCHBAY_DB_ADMIN_USER") != "" {
		required = append(required, "PATCHBAY_DB_ENGINE_PASSWORD")
	}
	return fromEnv(getenv, required)
}

// EngineConfigFromEnv reads the same variables for everything that signs in as
// EngineUser. It leaves out the passwords of the owner and the superuser.
func EngineConfigFromEnv(getenv func(string) string) (Config, error) {
	c, err := fromEnv(getenv, []string{"PATCHBAY_DB_ENGINE_PASSWORD"})
	c.AdminUser, c.AdminPassword, c.OwnerPassword = "", "", ""
	return c, err
}

func fromEnv(getenv func(string) string, required []string) (Config, error) {
	c := Config{
		Host:           getenv("PATCHBAY_DB_HOST"),
		Database:       getenv("PATCHBAY_DB_NAME"),
		AdminUser:      getenv("PATCHBAY_DB_ADMIN_USER"),
		AdminPassword:  getenv("PATCHBAY_DB_ADMIN_PASSWORD"),
		OwnerPassword:  getenv("PATCHBAY_DB_OWNER_PASSWORD"),
		EnginePassword: getenv("PATCHBAY_DB_ENGINE_PASSWORD"),
	}
	var errs []error
	for _, name := range append([]string{"PATCHBAY_DB_HOST", "PATCHBAY_DB_NAME"}, required...) {
		if getenv(name) == "" {
			errs = append(errs, fmt.Errorf("%s is not set", name))
		}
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
