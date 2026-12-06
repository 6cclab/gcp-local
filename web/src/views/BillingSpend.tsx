import { gcp, useFetch } from "../api";

interface SpendRow {
  project: string;
  service: string;
  serviceName: string;
  cost: number;
}

const dollars = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 6 });

export function BillingSpend() {
  const spend = useFetch(() => gcp<SpendRow[]>("billing", "/_gcp-local/billing/spend"), []);
  return (
    <section className="panel bk">
      <div className="ph">
        <h2>Estimated spend</h2>
        <span className="spacer"></span>
        <button className="btn" onClick={spend.reload}>Refresh spend</button>
      </div>
      {spend.error && <p className="err">{spend.error}</p>}
      {spend.loading && !spend.data && <p className="muted">Loading spend…</p>}
      {spend.data && (spend.data.length === 0 ? <p className="muted">No spend recorded.</p> : (
        <table style={{ width: "100%", textAlign: "left" }}>
          <thead><tr><th>Project</th><th>Service</th><th>Recorded cost (USD)</th></tr></thead>
          <tbody>
            {spend.data.map((row) => (
              <tr key={JSON.stringify([row.project, row.service])}>
                <td>{row.project}</td><td>{row.serviceName}</td><td>{dollars.format(row.cost)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ))}
    </section>
  );
}
