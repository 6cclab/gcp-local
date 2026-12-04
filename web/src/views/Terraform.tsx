// What Terraform manages, from the state of every configuration
// `local-stack terraform` has run in.

import { api, useFetch } from "../api";
import { useApp } from "../App";
import { serviceOf, type TFResource } from "../lib/terraform";
import { meta } from "../lib/services";
import { Icon } from "../ui";

export function Terraform() {
  const { project } = useApp();
  const tf = useFetch(() => api<{ resources: TFResource[]; errors: string[] }>("terraform"), []);
  const rs = (tf.data?.resources ?? []).filter((r) => !r.attributes.project || r.attributes.project === project);
  const dirs = [...new Set(rs.map((r) => r.dir))];
  return (
    <main className="main">
      <div className="head">
        <div>
          <div className="crumb">{project} / Terraform</div>
          <h1>Terraform</h1>
          <p>
            {rs.length} resources in {dirs.length === 1 ? "1 configuration" : `${dirs.length} configurations`}, read from the state{" "}
            <span className="mono">local-stack terraform</span> keeps.
          </p>
        </div>
      </div>
      {tf.data?.errors.map((e) => <p key={e} className="err">{e}</p>)}
      {tf.error && <p className="err">{tf.error}</p>}
      {tf.data && dirs.length === 0 && (
        <section className="panel">
          <div className="empty">
            No Terraform state yet. Run <span className="mono">local-stack terraform apply</span> in a configuration and its resources show here, marked tf in the lists.
          </div>
        </section>
      )}
      {dirs.map((d) => (
        <section key={d} className="panel" style={{ flex: "none" }}>
          <div className="ph">
            <Icon name="file-code-2" />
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
