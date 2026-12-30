-- Derived tokens that may only connect a machine. parent_kid must match the
-- account's current hub_tokens.kid, so resetting the main token kills them all.
create table if not exists hub_device_tokens (
  kid text primary key,
  user_id text not null,
  parent_kid text not null,
  pub text not null,
  priv text not null,
  token_hash text not null,
  token_prefix text not null,
  label text not null default '',
  replace_devices text not null default '[]',
  -- Last device id refused because another token holds it. Shown to the owner.
  refused_device text,
  created_at timestamptz not null default now(),
  expires_at timestamptz,
  last_used_at timestamptz
);
create index if not exists hub_device_tokens_user_idx on hub_device_tokens (user_id);
-- Key the machine last connected with. A machine token cannot take over an id
-- that is bound to another live key.
alter table devices add column if not exists kid text;
