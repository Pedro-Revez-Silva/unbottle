CREATE TABLE media_section_placements (
  media_id   INTEGER PRIMARY KEY REFERENCES media(id) ON DELETE CASCADE,
  section_id INTEGER REFERENCES sections(id) ON DELETE SET NULL,
  position   INTEGER NOT NULL
);
CREATE INDEX media_section_placements_section ON media_section_placements(section_id);
