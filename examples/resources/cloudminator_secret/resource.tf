variable "db_password" {
  type      = string
  sensitive = true
}

resource "cloudminator_secret" "db" {
  name   = "app-db"
  region = "eu-central-1"
  data = {
    username = "app"
    password = var.db_password
  }
}
