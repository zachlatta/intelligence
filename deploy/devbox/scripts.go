package devbox

import _ "embed"

// InstallScript is install/devbox-install, the Rescue installer the Robot provider copies to a box.
//
//go:embed install/devbox-install
var InstallScript []byte

// WipeScript is wipe/devbox-wipe, the wipe-and-verify script the Robot provider runs in Rescue
// before cancelling a box.
//
//go:embed wipe/devbox-wipe
var WipeScript []byte
