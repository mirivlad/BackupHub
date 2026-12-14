package remotemount

import (
	"strings"
	"testing"
)

func TestMountIdentity(t *testing.T) {
	target := Target(strings.Repeat("a", 64))
	line := "40 21 0:44 /sub " + target + " ro,nosuid,nodev,noexec,relatime - cifs //server/share ro\n"
	id, e := readIdentity(line, target, "smb")
	if e != nil || id.ID != "40" || id.Source != "//server/share" {
		t.Fatalf("identity=%+v err=%v", id, e)
	}
	for _, bad := range []string{"", strings.Replace(line, "ro,nosuid", "rw,nosuid", 1), strings.Replace(line, "nodev,", "", 1), strings.Replace(line, " - cifs ", " - ext4 ", 1), line + line} {
		if _, e = readIdentity(bad, target, "smb"); e == nil {
			t.Fatalf("accepted unsafe mountinfo %q", bad)
		}
	}
}
func TestMountRequestValidation(t *testing.T) {
	good := Request{Key: strings.Repeat("a", 64), Kind: "smb", Host: "files.local:1445", Share: "Shared files", Path: `Work\Documents`, Username: `DOMAIN\user`, Password: "with,comma"}
	if e := validate(good); e != nil {
		t.Fatal(e)
	}
	for _, change := range []func(*Request){
		func(r *Request) { r.Key = "../escape" }, func(r *Request) { r.Host = "-o" }, func(r *Request) { r.Share = "share,ro" }, func(r *Request) { r.Path = "sub/../bad" }, func(r *Request) { r.Password = "password\nusername=other" }, func(r *Request) { r.Username = "name\npassword=other" },
	} {
		r := good
		change(&r)
		if validate(r) == nil {
			t.Fatalf("accepted invalid request: %+v", r)
		}
	}
	if p, e := cleanSMBPath(good.Path); e != nil || p != "Work/Documents" {
		t.Fatalf("unexpected normalized path %q %v", p, e)
	}
}
