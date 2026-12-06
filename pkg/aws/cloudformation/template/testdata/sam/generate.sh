#!/bin/sh
# Regenerates the *.golden.json files: what the real SAM translator makes of
# each *.yaml here. It needs no AWS account or network after the install.
#
#   python3 -m venv /tmp/sam && /tmp/sam/bin/pip install aws-sam-translator==1.118.0 pyyaml
#   sh generate.sh /tmp/sam/bin/python
#
# The goldens in this directory came from aws-sam-translator 1.118.0.
python=${1:-python3}
cd "$(dirname "$0")" || exit 1
for template in *.yaml; do
	"$python" translate.py "$template" >"${template%.yaml}.golden.json" || exit 1
done
