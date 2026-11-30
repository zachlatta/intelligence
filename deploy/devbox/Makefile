# Devbox image, installer and wipe. See README.md. Outputs go to .factory-scratch/devbox (ignored).
.PHONY: image bucket upload dryrun test lint

# the rootfs .tar.zst, its .sha256 and its manifest.json in .factory-scratch/devbox/out
image:
	image/build

# the private image bucket: created if missing, then checked (reachable, unsigned listing refused).
# Same environment as upload.
bucket:
	./bucket create

# needs S3_ENDPOINT, S3_BUCKET and AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY in the environment;
# DRY_RUN=1 prints the plan. ARTIFACT= picks a file (default: the newest build).
upload:
	./upload $(ARTIFACT)

# QEMU/KVM dry run: encrypted boot with dropbear unlock, wipe verification passing and failing
dryrun:
	vm/dryrun $(ARTIFACT)

# the scripts' unit tests (also part of the repository's make test)
test:
	go test -count=1 .

lint:
	cd ../.. && shellcheck -x deploy/devbox/image/build deploy/devbox/install/devbox-install \
		deploy/devbox/wipe/devbox-wipe deploy/devbox/upload deploy/devbox/bucket deploy/devbox/vm/dryrun \
		deploy/devbox/vm/inside deploy/devbox/vm/scenario \
		deploy/devbox/image/rootfs/usr/local/sbin/devbox-firstboot
