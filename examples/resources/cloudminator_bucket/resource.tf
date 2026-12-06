resource "cloudminator_bucket" "backups" {
  name        = "acme-backups"
  region      = "eu-central-1"
  quota_bytes = 500 * 1024 * 1024 * 1024 # 500 GiB

  tags = {
    env = "prod"
  }
}

output "s3_endpoint" {
  value = cloudminator_bucket.backups.endpoint
}

# The name S3 clients use to address the bucket.
output "s3_bucket" {
  value = cloudminator_bucket.backups.s3_name
}
