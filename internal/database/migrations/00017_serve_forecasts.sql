-- +goose Up

-- Where KEDA reads forecasts from the agent, or empty when it can't.
ALTER TABLE agents ADD COLUMN forecast_address text NOT NULL DEFAULT '';

-- What the agent of the cluster answers KEDA, or null when that is nothing.
ALTER TABLE forecasts ADD COLUMN served json;
