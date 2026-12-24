package ssh

import (
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/PixlHead/patchbay/sdk"
)

// readKey reads the private key. Its errors quote nothing from the credential.
func readKey(private, passphrase sdk.Secret) (ssh.Signer, error) {
	pem := []byte(private.Reveal())
	signer, err := ssh.ParsePrivateKey(pem)
	if _, locked := errors.AsType[*ssh.PassphraseMissingError](err); locked {
		if passphrase.Reveal() == "" {
			return nil, sdk.Fail("bad_key", "the stored private key needs a passphrase, and the credential has none")
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(passphrase.Reveal()))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, sdk.Fail("bad_key", "the stored passphrase does not open the private key")
		}
	}
	if err != nil {
		return nil, sdk.Fail("bad_key", "the stored private key cannot be read")
	}
	return signer, nil
}

// hostKeys returns the check for the key that the server at addr shows, and the kinds
// of key to ask it for. It fails when known_hosts has no key for addr. Its errors quote
// nothing from the credential.
func hostKeys(known sdk.Secret, addr string) (ssh.HostKeyCallback, []string, error) {
	check, err := readKnownHosts(known.Reveal())
	if err != nil {
		return nil, nil, err
	}

	// A server has keys of several kinds and shows the one that the client prefers. It
	// has to be a kind that is listed, or the right server would seem to be a wrong one.
	// The check tells which keys it wants when it is shown one that nobody has.
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, nil, err
	}
	nobodys, err := ssh.NewPublicKey(public)
	if err != nil {
		return nil, nil, err
	}
	wanted, ok := errors.AsType[*knownhosts.KeyError](check(addr, &net.TCPAddr{}, nobodys))
	if !ok {
		return nil, nil, sdk.Fail("bad_host", "%s is not a valid address", addr)
	}
	if len(wanted.Want) == 0 {
		return nil, nil, sdk.Fail("unknown_host", "known_hosts has no key for %s", knownhosts.Normalize(addr))
	}
	lines := strings.Split(known.Reveal(), "\n")
	var algorithms []string
	for _, algorithm := range ssh.SupportedAlgorithms().HostKeys {
		if slices.ContainsFunc(wanted.Want, func(k knownhosts.KnownKey) bool {
			// The key of an authority can sign a host key of any kind.
			if strings.HasPrefix(strings.TrimLeft(lines[k.Line-1], " \t"), "@cert-authority") {
				return strings.Contains(algorithm, "-cert-")
			}
			return k.Key.Type() == keyType(algorithm)
		}) {
			algorithms = append(algorithms, algorithm)
		}
	}
	if len(algorithms) == 0 { // an empty list would mean the package's default
		return nil, nil, sdk.Fail("bad_known_hosts", "the keys that known_hosts has for %s are of kinds that are not supported", knownhosts.Normalize(addr))
	}
	return check, algorithms, nil
}

// readKnownHosts goes through a file, because the package reads nothing else, and its
// matching of hashed names, patterns and revoked keys is better not written again. The
// file holds public keys only, and is gone when this returns.
func readKnownHosts(text string) (ssh.HostKeyCallback, error) {
	file, err := os.CreateTemp("", "patchbay-known-hosts-")
	if err != nil {
		return nil, sdk.Fail("no_temp_file", "could not write known_hosts to a temporary file: %w", err)
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(text)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, sdk.Fail("no_temp_file", "could not write known_hosts to a temporary file: %w", err)
	}
	check, err := knownhosts.New(file.Name())
	if err != nil {
		return nil, sdk.Fail("bad_known_hosts", "the stored known_hosts cannot be read")
	}
	return check, nil
}

// keyType is the type of the key that a signature algorithm uses. RSA is the one with
// other names for its signatures.
func keyType(algorithm string) string {
	switch algorithm {
	case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
		return ssh.KeyAlgoRSA
	}
	return algorithm
}
