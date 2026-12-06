// What Terraform manages, from the state of every configuration
// `gcp-local terraform` or `aws-local terraform` has run in.

import { FileCode2Icon } from "lucide-react";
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
    <main className="main">
      <div className="head">
        <div>
          <div className="crumb">{scopeLabel(scope)} / Terraform</div>
          <h1>Terraform</h1>
          <p>
            {rs.length} resources in {dirs.length === 1 ? "1 configuration" : `${dirs.length} configurations`}, read from the state{" "}
            <span className="mono">{binary} terraform</span> keeps.
          </p>
        </div>
      </div>
      {tf.data?.errors.map((e) => <p key={e} className="err">{e}</p>)}
      {tf.error && <p className="err">{tf.error}</p>}
      {tf.data && dirs.length === 0 && (
        <section className="panel">
          <div className="empty">
            No Terraform state yet. Run <span className="mono">{binary} terraform apply</span> in a configuration and its resources show here, marked tf in the lists.
          </div>
        </section>
      )}
      {dirs.map((d) => (
        <section key={d} className="panel" style={{ flex: "none" }}>
          <div className="ph">
            <FileCode2Icon />
            <h2 className="mono" style={{ fontWeight: 500 }}>{d}</h2>
            <span className="meta">{rs.filter((r) => r.dir === d).length} resources</span>
          </div>
          <div className="table">
            {rs.filter((r) => r.dir === d).map((r) => (
              <div key={r.address} className="tr" style={{ gridTemplateColumns: "minmax(0,1fr) 180px minmax(0,1fr)" }}>
                <span className="mono ell">{r.address}</span>
                <span className="muted ell">{meta(serviceOf(r.type)).title}</span>
                <span className="mono faint ell">{String(r.attributes.id ?? "")}</span>
              </div>
            ))}
          </div>
        </section>
      ))}
    </main>
  );
}
