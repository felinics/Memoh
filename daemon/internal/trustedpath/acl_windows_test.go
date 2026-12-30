package trustedpath

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsACLPolicy(t *testing.T) {
	const user = "S-1-5-21-11-22-33-1001"
	self, err := windows.StringToSid(user)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, descriptor string
		ancestor         bool
		want             bool
	}{
		{"system read execute for user file", "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)", false, false},
		{"system read execute for ancestor or system runtime", "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)", true, true},
		{"personal", "O:" + user + "D:P(A;;FA;;;" + user + ")(A;;FA;;;SY)", false, true},
		{"personal shared", "O:" + user + "D:P(A;;FA;;;" + user + ")(A;;FRFX;;;BU)", false, false},
		{"individual installer retains write", "O:BAD:P(A;;FA;;;" + user + ")", false, false},
		{"public write", "O:SYD:P(A;;FW;;;BU)", false, false},
		{"can change ACL", "O:BAD:P(A;;WD;;;AU)", true, false},
		{"can replace children", "O:BAD:P(A;;0x40;;;BU)", true, false},
		{"no DACL", "O:BA", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if trustedDescriptor(sd, self, tc.ancestor) != tc.want {
				t.Fatalf("trustedDescriptor(ancestor=%t) != %t", tc.ancestor, tc.want)
			}
		})
	}
}
