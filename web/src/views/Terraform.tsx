// What Terraform manages, from the state of every configuration
// `gcp-local terraform` or `aws-local terraform` has run in.

import { FileCode2Icon } from "lucide-react";
import { Page, PageHeader } from "@/components/page";
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { api, useFetch } from "../api";
import { useApp } from "../App";
import { cloudNames } from "../lib/cloud";
import { scopeLabel } from "../lib/routes";
import { serviceOf, type TFResource } from "../lib/terraform";
import { meta } from "../lib/services";

export function Terraform() {
  const { scope, cloud } = useApp();
  const binary = cloudNames[cloud].binary;
  const tf = useFetch(() => api<{ resources: TFResource[]; errors: string[] }>("terraform"), []);
  // A GCP resource names its project; an AWS one doesn't name its account or region.
  const rs = (tf.data?.resources ?? []).filter((r) => scope.cloud === "aws" || !r.attributes.project || r.attributes.project === scope.project);
  const dirs = [...new Set(rs.map((r) => r.dir))];
  return (
    <Page>
      <PageHeader
        crumb={`${scopeLabel(scope)} / Terraform`}
        title="Terraform"
        description={
          <>
            {rs.length} resources in {dirs.length === 1 ? "1 configuration" : `${dirs.length} configurations`}, read from the state{" "}
            <span className="font-mono">{binary} terraform</span> keeps.
          </>
        }
      />
      {tf.data?.errors.map((e) => <Empty key={e} tone="error">{e}</Empty>)}
      {tf.error && <Empty tone="error">{tf.error}</Empty>}
      {tf.data && dirs.length === 0 && (
        <Card>
          <Empty>
            No Terraform state yet. Run <span className="font-mono">{binary} terraform apply</span> in a configuration and its resources show here, marked tf in the lists.
          </Empty>
        </Card>
      )}
      {dirs.map((d) => (
        <Card key={d} className="flex-none">
          <CardHeader>
            <FileCode2Icon />
            <CardTitle className="font-mono font-medium">{d}</CardTitle>
            <CardDescription className="ml-auto">{rs.filter((r) => r.dir === d).length} resources</CardDescription>
          </CardHeader>
          <Table aria-label={`Resources in ${d}`}>
            <colgroup>
              <col />
              <col className="w-[192px]" />
              <col />
            </colgroup>
            <TableBody>
              {rs.filter((r) => r.dir === d).map((r) => (
                <TableRow key={r.address}>
                  <TableCell className="font-mono">{r.address}</TableCell>
                  <TableCell className="text-muted-foreground">{meta(serviceOf(r.type)).title}</TableCell>
                  <TableCell className="font-mono text-faint">{String(r.attributes.id ?? "")}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </Card>
      ))}
    </Page>
  );
}
