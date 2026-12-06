terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
  }
}

variable "project" {
  type    = string
  default = "my-project"
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

resource "google_storage_bucket" "spark" {
  name          = "${var.project}-dataproc-example"
  location      = "EU"
  force_destroy = true
}

resource "google_storage_bucket_object" "input" {
  bucket  = google_storage_bucket.spark.name
  name    = "words.txt"
  content = "red blue red\nblue green\n"
}

resource "google_storage_bucket_object" "script" {
  bucket  = google_storage_bucket.spark.name
  name    = "words.py"
  content = <<-PYTHON
    import sys
    from pyspark.sql import SparkSession, functions as F

    spark = SparkSession.builder.appName("Word count").getOrCreate()
    (spark.read.text(sys.argv[1])
        .select(F.explode(F.split("value", " ")).alias("word"))
        .groupBy("word").count().coalesce(1)
        .write.mode("overwrite").json(sys.argv[2]))
  PYTHON
}

resource "google_storage_bucket_object" "init" {
  bucket  = google_storage_bucket.spark.name
  name    = "init.sh"
  content = "#!/bin/bash\necho 'Initializing Spark'\n"
}

resource "google_storage_bucket_object" "query" {
  bucket  = google_storage_bucket.spark.name
  name    = "check.sql"
  content = "SELECT 6 * 7 AS answer;\n"
}

resource "google_dataproc_cluster" "spark" {
  name   = "local-spark"
  region = "europe-west1"
  labels = { workflow = "example" }

  cluster_config {
    master_config {
      num_instances = 1
      machine_type  = "n2-standard-2"
    }
    worker_config {
      num_instances = 0
    }
    software_config {
      override_properties = {
        "dataproc:dataproc.allow.zero.workers" = "true"
        "spark:spark.sql.shuffle.partitions"   = "2"
      }
    }
    initialization_action {
      script      = "gs://${google_storage_bucket_object.init.bucket}/${google_storage_bucket_object.init.name}"
      timeout_sec = 60
    }
  }
}

resource "google_dataproc_job" "words" {
  region              = google_dataproc_cluster.spark.region
  wait_for_completion = true
  placement {
    cluster_name = google_dataproc_cluster.spark.name
  }
  pyspark_config {
    main_python_file_uri = "gs://${google_storage_bucket_object.script.bucket}/${google_storage_bucket_object.script.name}"
    args = [
      "gs://${google_storage_bucket_object.input.bucket}/${google_storage_bucket_object.input.name}",
      "gs://${google_storage_bucket.spark.name}/word-count"
    ]
  }
}

resource "google_dataproc_autoscaling_policy" "workers" {
  policy_id = "example-workers"
  location  = "europe-west1"
  worker_config {
    min_instances = 1
    max_instances = 2
  }
  basic_algorithm {
    yarn_config {
      graceful_decommission_timeout = "30s"
      scale_up_factor               = 0.5
      scale_down_factor             = 0.5
    }
  }
}

resource "google_dataproc_batch" "sql" {
  batch_id = "example-sql"
  location = "europe-west1"
  spark_sql_batch {
    query_file_uri = "gs://${google_storage_bucket_object.query.bucket}/${google_storage_bucket_object.query.name}"
  }
}


resource "google_dataproc_workflow_template" "example" {
  name     = "example-workflow"
  location = "europe-west1"

  placement {
    cluster_selector {
      cluster_labels = google_dataproc_cluster.spark.labels
    }
  }

  jobs {
    step_id = "first"
    spark_sql_job {
      query_file_uri = "gs://${google_storage_bucket_object.query.bucket}/${google_storage_bucket_object.query.name}"
    }
  }

  jobs {
    step_id               = "second"
    prerequisite_step_ids = ["first"]
    spark_sql_job {
      query_file_uri = "gs://${google_storage_bucket_object.query.bucket}/${google_storage_bucket_object.query.name}"
    }
  }
}
