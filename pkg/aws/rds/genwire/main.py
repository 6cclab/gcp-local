"""Generate RDS Query structs from the Apache-2.0 AWS Smithy model."""
import argparse
import json
import pathlib
import subprocess
import urllib.request

COMMIT = "00963cb6e3bd2cee061a279682a744bf54e544b2"
MODEL = (
    f"https://raw.githubusercontent.com/aws/api-models-aws/{COMMIT}"
    "/models/rds/service/2014-10-31/rds-2014-10-31.json"
)
PREFIX = "com.amazonaws.rds#"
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
AddTagsToResource CopyDBClusterSnapshot CopyDBSnapshot
CreateDBCluster CreateDBClusterParameterGroup CreateDBClusterSnapshot
CreateDBInstance CreateDBInstanceReadReplica CreateDBParameterGroup CreateDBSnapshot
CreateDBSubnetGroup CreateOptionGroup DeleteDBCluster DeleteDBClusterParameterGroup
DeleteDBClusterSnapshot DeleteDBInstance DeleteDBParameterGroup DeleteDBSnapshot
DeleteDBSubnetGroup DeleteOptionGroup DescribeDBClusterParameterGroups
DescribeDBClusterParameters DescribeDBClusterSnapshots DescribeDBClusters
DescribeDBEngineVersions DescribeDBInstances DescribeDBParameterGroups
DescribeDBParameters DescribeDBSnapshots DescribeDBSubnetGroups DescribeGlobalClusters
DescribeOptionGroups DescribePendingMaintenanceActions FailoverDBCluster
ListTagsForResource ModifyDBCluster ModifyDBClusterParameterGroup ModifyDBInstance
ModifyDBParameterGroup ModifyDBSubnetGroup ModifyOptionGroup RebootDBInstance
RemoveTagsFromResource ResetDBClusterParameterGroup ResetDBParameterGroup
RestoreDBClusterFromSnapshot RestoreDBInstanceFromDBSnapshot StartDBInstance StopDBInstance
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
    return f"""// Code generated from the AWS RDS Smithy model (2014-10-31), Apache-2.0. DO NOT EDIT.

package rds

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
