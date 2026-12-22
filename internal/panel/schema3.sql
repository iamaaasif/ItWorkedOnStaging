-- Free words to find servers and apps by.
CREATE TABLE tags (
  kind TEXT NOT NULL, ref TEXT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY (kind, ref, tag)
) STRICT;

-- What belongs to a product but isn't an app of this panel: an App Platform
-- app or a managed database cluster, by its DigitalOcean ID.
CREATE TABLE product_links (
  product_id INTEGER NOT NULL REFERENCES products(id) ON DELETE CASCADE, environment TEXT NOT NULL,
  kind TEXT NOT NULL, ref TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY (kind, ref, product_id, environment)
) STRICT;
