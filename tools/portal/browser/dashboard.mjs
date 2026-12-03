import { chromium } from "playwright";
import assert from "node:assert/strict";
import {mkdir} from "node:fs/promises";

let raw="";for await(const chunk of process.stdin)raw+=chunk;
const input=JSON.parse(raw);
const browser=await chromium.launch({headless:true});
try{
 const context=await browser.newContext({ignoreHTTPSErrors:true});
 await context.addInitScript(({tenant,token})=>localStorage.setItem("auth.tenant",JSON.stringify({id:tenant,accessToken:token})),input);
 const page=await context.newPage();const errors=[];page.on("pageerror",error=>errors.push(error.message));
 if(input.artifacts)await mkdir(input.artifacts,{recursive:true});
 const screenshot=async name=>{if(input.artifacts)await page.screenshot({path:input.artifacts+"/"+name+".png",fullPage:true})};
 await page.goto(input.origin+"/portal");
 await page.getByLabel("Slug portal").waitFor();
 await page.getByLabel("Nama brand").fill("Synthetic browser shop");
 await page.getByLabel("WhatsApp bantuan").fill("+628123456789");
 await page.getByRole("button",{name:"Simpan portal"}).click();
 await page.getByText("Portal berhasil disimpan",{exact:true}).waitFor();
 await page.reload();await page.getByLabel("Slug portal").waitFor();
 assert.equal(await page.getByLabel("Slug portal").isDisabled(),true);
 assert.equal(await page.getByLabel("API key Notipay").inputValue(),"");
 for(const secret of ["cp10-canary-notipay-secret","cp10-canary-hook-secret"]){assert.equal((await page.content()).includes(secret),false);assert.equal(await page.evaluate(secret=>Object.values(localStorage).some(v=>v.includes(secret)),secret),false);}
 assert.equal(await page.getByLabel("Webhook secret Notipay").inputValue(),"");
 assert.equal(await page.getByLabel("Nama brand").inputValue(),"Synthetic browser shop");
 const saved=await page.evaluate(async()=>{const auth=JSON.parse(localStorage.getItem("auth.tenant"));return (await fetch("/_tenant-api/portal",{headers:{authorization:"VC "+auth.accessToken,"x-tenant-id":auth.id}})).json()});
 assert.equal(saved.data.brand_name,"Synthetic browser shop");assert.equal(saved.data.api_key,undefined);assert.equal(saved.data.webhook_secret,undefined);
 assert.equal(await page.getByLabel("API key Notipay").inputValue(),"");
 await page.getByRole("button",{name:"Pilih Logo portal",exact:true}).click();
 const dialog=page.getByRole("dialog",{name:"Pilih Logo portal"});
 const upload=page.waitForResponse(response=>response.url().endsWith("/_tenant-api/media")&&response.request().method()==="POST");
 await dialog.getByLabel("Unggah gambar").setInputFiles({name:"synthetic-logo.png",mimeType:"image/png",buffer:Buffer.from(input.png,"base64")});
 assert.equal((await upload).status(),201,"synthetic image upload failed");
 await page.getByRole("button",{name:"Ganti Logo portal",exact:true}).waitFor();
 await page.getByRole("button",{name:"Simpan portal"}).click();await page.getByText("Portal berhasil disimpan",{exact:true}).waitFor();
 await page.reload();await page.getByRole("button",{name:"Ganti Logo portal",exact:true}).waitFor();
 await page.goto(input.origin+"/media");await page.getByRole("button",{name:"Hapus synthetic-logo.png",exact:true}).click();await page.getByRole("button",{name:"Hapus gambar",exact:true}).click();
 await page.getByRole("alert").filter({hasText:"masih digunakan"}).waitFor();
 await screenshot("media-in-use");
 await page.goto(input.origin+"/promo");await page.getByRole("button",{name:"Tambah promo",exact:true}).click();
 const promoDialog=page.getByRole("dialog",{name:"Tambah promo"});await promoDialog.getByLabel("Kode promo").fill("SAVE15");await promoDialog.getByRole("button",{name:"Simpan promo"}).click();
 await page.getByRole("button",{name:"Edit SAVE15"}).waitFor();
 await page.getByRole("button",{name:"Edit SAVE15"}).click();await page.getByRole("dialog",{name:"Edit promo"}).getByLabel("Promo aktif").uncheck();await page.getByRole("button",{name:"Simpan promo"}).click();
 await page.getByText("Nonaktif",{exact:true}).waitFor();
 for(const [code,kind,value,example] of [["LESS2000","Nominal","2000","Rp7.000 −Rp2.000 → Rp5.000."],["PRICE2000","Harga produk","2000","Harga produk Rp2.000 → Rp2.000, bukan diskon Rp2.000."]]){
  await page.getByRole("button",{name:"Tambah promo",exact:true}).click();const form=page.getByRole("dialog",{name:"Tambah promo"});await form.getByLabel("Kode promo").fill(code);await form.getByLabel("Tipe diskon").click();await page.getByRole("option",{name:kind,exact:true}).click();await form.getByText(example,{exact:true}).waitFor();await form.getByLabel("Nilai diskon").fill(value);await form.getByLabel("Target promo").click();await page.getByRole("option",{name:"Synthetic listing",exact:true}).click();await form.getByRole("button",{name:"Simpan promo"}).click();await page.getByRole("button",{name:"Edit "+code,exact:true}).waitFor();
 }
 await page.goto(input.origin+"/platform-product/1");
 await page.getByLabel("Platform",{exact:true}).waitFor();assert.equal(await page.getByLabel("Platform",{exact:true}).isDisabled(),true);
 await page.getByLabel("Nama Produk Platform").fill("Synthetic portal listing");await page.getByRole("button",{name:"Tambah aturan"}).click();await page.getByLabel("Aturan 1").fill("Synthetic rule");
 await page.getByRole("button",{name:"Tambah langkah",exact:true}).click();await page.getByLabel("Judul langkah 1").fill("Synthetic first");await page.getByLabel("Deskripsi langkah 1").fill("Synthetic first description");
 await page.getByRole("button",{name:"Tambah langkah",exact:true}).click();await page.getByLabel("Judul langkah 2").fill("Synthetic second");await page.getByLabel("Deskripsi langkah 2").fill("Synthetic second description");
 await page.getByRole("button",{name:"Naikkan langkah 2",exact:true}).click();
 for(const label of ["Gambar produk","Gambar langkah 1"]){
  assert.equal(await page.getByLabel("Judul langkah 1",{exact:true}).isVisible(),true,"guide collapsed before "+label);
  await page.getByRole("button",{name:"Pilih "+label,exact:true}).click();await page.getByRole("dialog",{name:"Pilih "+label,exact:true}).getByRole("button",{name:"Pilih synthetic-logo.png",exact:true}).click();
  await page.getByRole("dialog",{name:"Pilih "+label,exact:true}).waitFor({state:"hidden",timeout:5000});
 }
 await page.getByLabel("Aktifkan inbox").check();await page.getByRole("button",{name:/Pilih subject inbox/}).click();
 const subjects=page.getByRole("dialog",{name:"Subject inbox"});await subjects.getByLabel("Synthetic login",{exact:true}).check();
 await page.setViewportSize({width:320,height:720});assert.equal(await subjects.evaluate(el=>{const r=el.getBoundingClientRect();return r.top>=0&&r.bottom<=window.innerHeight&&el.scrollHeight>el.clientHeight}),true,"many-subject mobile dialog must scroll inside viewport");
 await subjects.getByRole("button",{name:"Berikutnya",exact:true}).click();await subjects.getByRole("checkbox").first().waitFor();await subjects.getByRole("checkbox").first().check();
 await subjects.getByRole("button",{name:"Sebelumnya",exact:true}).click();await subjects.getByLabel("Synthetic login",{exact:true}).waitFor();assert.equal(await subjects.getByLabel("Synthetic login",{exact:true}).isChecked(),true);
 await screenshot("subjects-mobile-paged");await subjects.getByRole("button",{name:"Selesai memilih subject"}).click();await page.setViewportSize({width:1280,height:900});
 await page.getByRole("button",{name:"Ubah Produk Platform",exact:true}).click();await page.waitForURL(/\/platform-product(?:\?.*)?$/);
 await page.goto(input.origin+"/platform-product/1");await page.getByLabel("Judul langkah 1").waitFor();assert.equal(await page.getByLabel("Judul langkah 1").inputValue(),"Synthetic second");assert.equal(await page.getByLabel("Aturan 1").inputValue(),"Synthetic rule");
 await screenshot("listing-ordered-guides");
 await page.goto(input.origin+"/platform-product/2");await page.getByLabel("Variant (Opsional)").waitFor();assert.equal(await page.getByLabel("Variant (Opsional)").inputValue(),"Legacy variant");
 await page.getByLabel("Nama Produk Platform").fill("Synthetic updated Shopee");await page.getByRole("button",{name:"Ubah Produk Platform",exact:true}).click();await page.waitForURL(/\/platform-product(?:\?.*)?$/);
 await page.goto(input.origin+"/platform-product/2");await page.getByLabel("Variant (Opsional)").waitFor();assert.equal(await page.getByLabel("Variant (Opsional)").inputValue(),"Legacy variant");
 await page.goto(input.origin+"/account");await page.getByRole("button",{name:/^Profil /}).first().click();
 const profile=page.getByRole("dialog",{name:/Profil/});await profile.getByText("Reserved",{exact:true}).waitFor();assert.equal(await profile.getByText("Reserved",{exact:true}).count(),1);assert.equal(await profile.getByRole("button",{name:"Tambah User",exact:false}).count(),4);
 await screenshot("reserved-real-hold");
 await profile.getByRole("button",{name:"Tambah User",exact:false}).first().click();const addUser=page.getByRole("dialog",{name:"Buat User Akun"});await addUser.getByLabel("Nama User").fill("Stale synthetic attempt");await addUser.getByLabel("Simpan Transaksi").uncheck();
 await page.evaluate(async()=>{const auth=JSON.parse(localStorage.getItem("auth.tenant"));const headers={authorization:"VC "+auth.accessToken,"x-tenant-id":auth.id,"Content-Type":"application/json"};for(let i=0;i<4;i++){const response=await fetch("/_tenant-api/account-user",{method:"POST",headers,body:JSON.stringify({name:"Synthetic concurrent user "+i,product_variant_id:"1",account_profile_id:"1"})});if(response.status!==201)throw new Error("synthetic capacity fill failed")}});
 const stale=page.waitForResponse(response=>response.url().endsWith("/_tenant-api/account-user")&&response.request().method()==="POST");await addUser.getByRole("button",{name:"Submit",exact:true}).click();assert.equal((await stale).status(),409);
 await page.getByText(/Gagal membuat user akun/).waitFor();await profile.getByText("Synthetic concurrent user 3",{exact:true}).waitFor();assert.equal(await profile.getByRole("button",{name:"Tambah User",exact:false}).count(),0);
 await profile.getByRole("button",{name:"Close",exact:true}).click();
 // An independent operator revision makes this saved form stale; do not
 // overwrite their change or silently replace the typed brand on focus.
 await page.goto(input.origin+"/portal");await page.getByLabel("Nama brand").waitFor();await page.getByLabel("Nama brand").fill("Typed stale edit");
 await page.evaluate(async()=>{const auth=JSON.parse(localStorage.getItem("auth.tenant"));const headers={authorization:"VC "+auth.accessToken,"x-tenant-id":auth.id,"Content-Type":"application/json"};const {data}=await(await fetch("/_tenant-api/portal",{headers})).json();const {slug,brand_name,whatsapp,theme,sales_enabled,merchant_code,logo_media_id,revision}=data;const response=await fetch("/_tenant-api/portal",{method:"PUT",headers,body:JSON.stringify({slug,brand_name:"Independent operator",whatsapp,theme,sales_enabled,merchant_code,logo_media_id,revision})});if(!response.ok)throw new Error("synthetic operator save failed")});
 await page.getByRole("button",{name:"Simpan portal"}).click();await page.getByRole("alert").filter({hasText:"Konfigurasi telah berubah"}).waitFor();assert.equal(await page.getByLabel("Nama brand").inputValue(),"Typed stale edit");
 await page.getByRole("button",{name:"Muat ulang konfigurasi"}).click();await page.waitForFunction(()=>document.querySelector('input[name="brand_name"]')?.value==="Independent operator");
 await page.goto(input.origin+"/transaction");await page.getByPlaceholder("Cari Customer / ID Transaksi...").fill(input.ap);await page.getByText(input.ap,{exact:true}).waitFor();await page.getByText("Atlas Portal",{exact:true}).last().waitFor();await page.getByText(/7.037/).waitFor();
 await screenshot("ap-search");
 await page.goto(input.origin+"/portal");await page.getByLabel("Nama brand").waitFor();
 for(const width of [320,375,1280]){await page.setViewportSize({width,height:900});assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),true,"portal form overflow at "+width);await screenshot("portal-"+width);}
 await page.getByRole("button",{name:"Ganti Logo portal",exact:true}).focus();await page.keyboard.press("Enter");await page.getByRole("dialog",{name:"Pilih Logo portal"}).waitFor();await page.keyboard.press("Escape");await page.getByRole("dialog",{name:"Pilih Logo portal"}).waitFor({state:"hidden"});
  await page.getByRole("combobox",{name:"Tema portal",exact:true}).click();await page.getByRole("option",{name:"Gelap",exact:true}).click();await page.getByRole("button",{name:"Simpan portal",exact:true}).click();await page.getByText("Portal berhasil disimpan",{exact:true}).waitFor();await page.reload();await page.getByRole("region",{name:"Pratinjau tema portal"}).getByText("Pratinjau tema gelap",{exact:true}).waitFor();await screenshot("portal-dark-preview");
 assert.deepEqual(errors,[]);
  console.log("PASS dashboard real authenticated API config/Media/promo/ordered listing/Shopee/Reserved/stale409/AP/mobile/keyboard");
}finally{await browser.close()}
