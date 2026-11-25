#!/bin/sh
# Adapted from Glue for XNet (see docs/development.md).

# Run only after stopping the test containers and deleting their netns.
rm -rf -- /var/lib/cni/test-xnet /var/lib/cni/networks/test-xnet
