terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.75.0"
    }
  }
}

provider "aws" {}

data "aws_ssm_parameter" "debian" {
  name = "/aws/service/debian/release/12/latest/amd64"
}

resource "aws_launch_template" "example" {
  name          = "example-autoscaling"
  image_id      = nonsensitive(data.aws_ssm_parameter.debian.value)
  instance_type = "t3.micro"
}

resource "aws_autoscaling_group" "example" {
  name               = "example-autoscaling"
  min_size           = 1
  max_size           = 3
  desired_capacity   = 2
  availability_zones = ["us-east-1a", "us-east-1b"]

  # These provider settings have no remote value for Terraform to import.
  lifecycle {
    ignore_changes = [
      force_delete,
      force_delete_warm_pool,
      ignore_failed_scaling_activities,
      wait_for_capacity_timeout,
    ]
  }

  capacity_reservation_specification {
    capacity_reservation_preference = "default"
  }

  launch_template {
    id      = aws_launch_template.example.id
    version = "$Latest"
  }

  tag {
    key                 = "Name"
    value               = "example-autoscaling"
    propagate_at_launch = true
  }
}

resource "aws_autoscaling_policy" "cpu" {
  name                   = "target-cpu"
  autoscaling_group_name = aws_autoscaling_group.example.name
  policy_type            = "TargetTrackingScaling"

  target_tracking_configuration {
    target_value = 55

    predefined_metric_specification {
      predefined_metric_type = "ASGAverageCPUUtilization"
    }
  }
}

resource "aws_autoscaling_policy" "backlog" {
  name                      = "scale-on-backlog"
  autoscaling_group_name    = aws_autoscaling_group.example.name
  policy_type               = "StepScaling"
  adjustment_type           = "ChangeInCapacity"
  metric_aggregation_type   = "Average"
  estimated_instance_warmup = 60

  step_adjustment {
    metric_interval_lower_bound = 0
    scaling_adjustment          = 1
  }
}

resource "aws_cloudwatch_metric_alarm" "backlog" {
  alarm_name          = "example-autoscaling-backlog"
  namespace           = "Example/Workers"
  metric_name         = "Backlog"
  comparison_operator = "GreaterThanThreshold"
  statistic           = "Average"
  threshold           = 20
  evaluation_periods  = 1
  period              = 60
  alarm_actions       = [aws_autoscaling_policy.backlog.arn]
}

resource "aws_autoscaling_schedule" "january" {
  scheduled_action_name  = "january-capacity"
  autoscaling_group_name = aws_autoscaling_group.example.name
  recurrence             = "0 9 1 1 *"
  time_zone              = "America/New_York"
  min_size               = 1
  max_size               = 3
  desired_capacity       = 3
}

resource "aws_autoscaling_lifecycle_hook" "launch" {
  name                   = "prepare-worker"
  autoscaling_group_name = aws_autoscaling_group.example.name
  lifecycle_transition   = "autoscaling:EC2_INSTANCE_LAUNCHING"
  heartbeat_timeout      = 60
  default_result         = "CONTINUE"
}

output "launch_template_id" {
  value = aws_launch_template.example.id
}
