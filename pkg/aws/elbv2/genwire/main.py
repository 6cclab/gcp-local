"""Generate ELBv2 Query structs from the Apache-2.0 AWS Smithy model."""
import argparse
import json
import pathlib
import subprocess
import urllib.request

COMMIT = "00963cb6e3bd2cee061a279682a744bf54e544b2"
MODEL = (
    f"https://raw.githubusercontent.com/aws/api-models-aws/{COMMIT}"
    "/models/elastic-load-balancing-v2/service/2015-12-01/elastic-load-balancing-v2-2015-12-01.json"
)
PREFIX = "com.amazonaws.elasticloadbalancingv2#"
SCALARS = {
    "string": "*string",
    "integer": "*int",
    "long": "*int64",
    "boolean": "*bool",
    "double": "*float64",
    "float": "*float32",
    "timestamp": "protocol.Time",
    "enum": "*string",
    "blob": "[]byte",
}

operations = """
AddListenerCertificates AddTags CreateListener CreateLoadBalancer CreateRule CreateTargetGroup
CreateTrustStore DeleteListener DeleteLoadBalancer DeleteRule DeleteTargetGroup DeleteTrustStore
DeregisterTargets DescribeListenerAttributes DescribeListenerCertificates DescribeListeners
DescribeLoadBalancerAttributes DescribeLoadBalancers DescribeRules DescribeTags
DescribeTargetGroupAttributes DescribeTargetGroups DescribeTargetHealth DescribeTrustStores
ModifyListener ModifyListenerAttributes ModifyLoadBalancerAttributes ModifyRule ModifyTargetGroup
ModifyTargetGroupAttributes ModifyTrustStore RegisterTargets RemoveListenerCertificates RemoveTags
SetIpAddressType SetRulePriorities SetSecurityGroups SetSubnets
""".split()


def generate(shapes):
    structures = {}

    def xml_name(member, default):
        return member.get("traits", {}).get("smithy.api#xmlName", default)

    def go_type(target):
        name = target.split("#")[1]
        shape = shapes[target]
        kind = shape["type"]
        if kind == "list":
            return "[]" + go_type(shape["member"]["target"]).lstrip("*")
        if kind == "map":
            return "map[string]" + go_type(shape["value"]["target"]).lstrip("*")
        if kind != "structure":
            return SCALARS[kind]
        if name in structures:
            return "*" + name
        structures[name] = ""
        fields = []
        for field, member in shape.get("members", {}).items():
            child = shapes[member["target"]]
            wire = xml_name(member, field)
            if child["type"] == "list":
                item = xml_name(child["member"], "member")
                if item != "member":
                    wire += ",member=" + item
            tag = f'json:"{field},omitempty"'
            if wire != field:
                tag += f' query:"{wire}"'
            fields.append(f' {field} {go_type(member["target"])} `{tag}`')
        body = "\n".join(fields)
        structures[name] = f"type {name} struct {{\n{body}\n}}\n"
        return "*" + name

    registrations = []
    for operation in sorted(operations):
        shape = shapes[PREFIX + operation]
        request = go_type(shape["input"]["target"]).lstrip("*")
        target = shape["output"]["target"]
        response = "struct{}" if target == "smithy.api#Unit" else go_type(target).lstrip("*")
        registrations.append(f' register[{request}, {response}](s, "{operation}")')

    declarations = "\n".join(structures[name] for name in sorted(structures))
    calls = "\n".join(registrations)
    return f"""// Code generated from the AWS ELBv2 Smithy model (2015-12-01), Apache-2.0. DO NOT EDIT.

package elbv2

import "github.com/6cclab/stackyard/pkg/aws/protocol"

{declarations}
func (s *Service) register() {{
{calls}
}}
"""


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", type=pathlib.Path, help="Use a local copy of the pinned model")
    args = parser.parse_args()
    if args.model:
        model = json.loads(args.model.read_bytes())
    else:
        with urllib.request.urlopen(MODEL, timeout=30) as response:
            model = json.load(response)
    formatted = subprocess.run(
        ["gofmt"], input=generate(model["shapes"]), text=True, capture_output=True, check=True
    ).stdout
    output = pathlib.Path(__file__).resolve().parent.parent / "wire.go"
    output.write_text(formatted)


if __name__ == "__main__":
    main()
