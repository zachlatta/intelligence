package devbox

import _ "embed"

// InstallScript is install/devbox-install, the Rescue installer the Robot provider copies to a box.
//
//go:embed install/devbox-install
var InstallScript []byte

// UnlockScript is install/devbox-unlock, the initramfs unlock command (dropbear's forced command).
// The Robot provider copies it to Rescue beside devbox-install, which installs it on the box.
//
//go:embed install/devbox-unlock
var UnlockScript []byte

// DiagnoseScript is diagnose/devbox-diagnose, which reads in Rescue why an unlocked box never joined,
// before the wipe.
//
//go:embed diagnose/devbox-diagnose
var DiagnoseScript []byte

// WipeScript is wipe/devbox-wipe, the wipe-and-verify script the Robot provider runs in Rescue
// before cancelling a box.
//
//go:embed wipe/devbox-wipe
var WipeScript []byte
