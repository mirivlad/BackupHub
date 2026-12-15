package backup

import (
	"errors"
	"strings"

	smbauth "github.com/hirochachacha/go-smb2/v2/auth"
)

func splitSMBUsername(raw string) (domain, user string, err error) {
	user = raw
	if d, u, ok := strings.Cut(raw, "\\"); ok {
		domain, user = d, u
		if domain == "" {
			return "", "", errors.New("invalid SMB domain or username")
		}
	}
	if user == "" || strings.ContainsAny(user, "\\%\x00\r\n=") || strings.ContainsAny(domain, "\\/%\x00\r\n=") {
		return "", "", errors.New("invalid SMB domain or username")
	}
	return domain, user, nil
}
func smbCredentials(c Settings, password string) (smbauth.NTLMCredential, error) {
	domain, user, err := splitSMBUsername(c.Username)
	if err != nil {
		return smbauth.NTLMCredential{}, err
	}
	cred := smbauth.NTLMCredential{User: user, Password: password}
	if domain != "" {
		cred.Domain = &domain
	}
	return cred, nil
}
func normalizeSMBLogin(in *CreateSource) error {
	if in.Kind != "smb" && in.Kind != smb1Kind {
		in.Domain = ""
		return nil
	}
	domain, user, err := splitSMBUsername(in.Username)
	if err != nil {
		return err
	}
	if in.Domain != "" {
		if domain != "" && !strings.EqualFold(domain, in.Domain) {
			return errors.New("invalid SMB domain or username")
		}
		domain = in.Domain
	}
	in.Username = user
	if domain != "" {
		in.Username = domain + "\\" + user
	}
	_, _, err = splitSMBUsername(in.Username)
	return err
}
func exposeSMBLogin(out *Source) {
	if out.Kind != "smb" && out.Kind != smb1Kind {
		return
	}
	// Keep the historical username field intact for old API clients.
	domain, _, err := splitSMBUsername(out.Username)
	if err == nil {
		out.Domain = domain
	}
}
