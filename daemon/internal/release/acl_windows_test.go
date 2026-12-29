package release

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsLauncherRequiresPersonalInstallation(t *testing.T) {
	const user = "S-1-5-21-11-22-33-1001"
	self, err := windows.StringToSid(user)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, descriptor string
		personal         bool
	}{
		{"system read execute", "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)", false},
		{"personal", "O:" + user + "D:P(A;;FA;;;" + user + ")(A;;FA;;;SY)", true},
		{"personal shared", "O:" + user + "D:P(A;;FA;;;" + user + ")(A;;FRFX;;;BU)", false},
		{"individual installer retains write", "O:BAD:P(A;;FA;;;" + user + ")", false},
		{"public write", "O:SYD:P(A;;FW;;;BU)", false},
		{"can change ACL", "O:BAD:P(A;;WD;;;AU)", false},
		{"can replace children", "O:BAD:P(A;;0x40;;;BU)", false},
		{"no DACL", "O:BA", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if trustedDescriptor(sd, self, false) != tc.personal {
				t.Fatal("installation accepted under the wrong policy")
			}
		})
	}
}
