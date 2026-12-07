terraform {
  required_providers {
    cloudminator = {
      source = "cloudminator/cloudminator"
    }
  }
}

# Credentials are best supplied through the environment:
#   CLOUDMINATOR_API_KEY, CLOUDMINATOR_ORG, CLOUDMINATOR_PROJECT
provider "cloudminator" {
  org     = "acme"
  project = "default"

  # Optional: defaults to https://api.cloudminator.com. CLOUDMINATOR_ENDPOINT also works.
  # endpoint = "https://api.example.com"
}
