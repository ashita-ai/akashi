-- 117: Record successful extraction with no eligible claims.
-- A new extraction mode can revisit the decision without inventing a claim.
ALTER TABLE decisions ADD COLUMN empty_claims_version TEXT;
