// Run against TestRecognitionSizeBrowserFixture with a fresh synthetic DB.
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const assert = require('node:assert/strict');
const base = require('node:fs').readFileSync(process.env.ALEXANDRIA_SIZE_BROWSER + '/url', 'utf8');
(async () => {
  const browser = await chromium.launch({executablePath:'/usr/bin/google-chrome',headless:true});
  try {
    for (const [width,lang] of [[1440,'en'],[390,'es'],[412,'en']]) {
      const page = await browser.newPage({viewport:{width,height:840}});
      page.setDefaultTimeout(4000);
      await page.context().addCookies([{name:'alexandria_lang',value:lang,url:base}]);
      await page.goto(base+'/settings/automatic');
      const form = page.locator('#folder-policy');
      const mode = value => form.locator('input[value="'+value+'"]');
      const save = async () => {
        await Promise.all([page.waitForNavigation(), form.locator('button').click()]);
      };
      assert(await mode('all').isChecked());
      const aligned = await form.locator('input[type=radio]').evaluateAll(radios =>
        radios.map(radio => {
          const range = document.createRange();
          range.selectNodeContents(radio.nextSibling);
          const line = range.getClientRects()[0];
          const button = radio.getBoundingClientRect();
          const center = button.top + button.height / 2;
          return line.left >= button.right && line.top <= center && center <= line.bottom;
        }));
      assert.deepEqual(aligned, [true, true, true], 'Radio labels must start beside their controls');
      await mode('include').check();
      await mode('Work').check();
      assert(await mode('Child').isChecked() && await mode('Child').isDisabled());
      assert.equal(await form.locator('output').first().textContent(),'1');
      assert(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));
      await save();
      assert(await mode('include').isChecked());
      await mode('all').check();
      assert.equal(await page.locator('#folder-added').textContent(),'1');
      await save();
      assert(await mode('all').isChecked());
      await page.close();
      console.log(width,lang,'passed');
    }
  } finally { await browser.close(); }
})().catch(e=>{console.error(e);process.exitCode=1});
