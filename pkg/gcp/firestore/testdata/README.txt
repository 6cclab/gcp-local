Genuine production Datastore/Firestore managed export (Datastore mode), made
by Google Cloud and published as a public sample for BigQuery loading docs.

Source:   gs://cloud-samples-data/bigquery/us-states/2021-07-02T16:04:48_70344/
          (public bucket, fetched over plain HTTPS without credentials)
Referenced by: googleapis/google-cloud-python (Apache-2.0), commit
          10fc96b6b29520f7352945240d47f987b5faddd0,
          packages/google-cloud-bigquery/samples/snippets/load_table_uri_firestore.py
Object generation 1625246960468411 (output-0), created 2021-07-02.
Content: kind "us-states", 50 entities (name, post_abbr, year), app
         "d~swast-firestore", written by Google's export service.

License: the objects carry no license of their own. They are Google's
public sample data for Apache-2.0 sample code and the BigQuery docs; treat
the redistribution terms as unconfirmed.

Files are byte-for-byte copies. Layout (kind_ directory, plain
PREFIX.overall_export_metadata) is what Google writes, except that the
metadata file is stored as export.overall_export_metadata: Go module zips
refuse the colon in 2021-07-02T16:04:48_70344, so `go install` would fail.
The test uploads it under its original name.
