-- A personal repository's brag document may be offered as a new Projects entry
-- on tailored CVs. The user can switch that off per document.
ALTER TABLE brag_documents ADD COLUMN IF NOT EXISTS use_as_project BOOLEAN NOT NULL DEFAULT true;
