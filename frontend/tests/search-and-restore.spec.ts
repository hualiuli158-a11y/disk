import { expect, test } from '@playwright/test';

test.use({ timezoneId: 'Asia/Shanghai' });

test('combines search scope, nested files and inclusive dates', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button', { name: '搜索', exact: true }).click();
  await page.getByPlaceholder('搜索文件或文件夹').fill('项目计划');
  const matches = page.locator('.search-row').filter({ hasText: '项目计划.md' });
  await expect(matches).toHaveCount(2);
  const type = page.getByRole('combobox', { name: '文件类型' });
  await type.selectOption('folder');
  await expect(page.getByText('没有找到')).toBeVisible();
  await page.getByRole('button', { name: '清除类型筛选' }).click();
  await expect(type).toHaveValue('all');
  await expect(matches).toHaveCount(2);
  await type.selectOption('file');
  await page.getByRole('button', { name: '全部目录' }).click();
  const dialog = page.getByRole('dialog', { name: '选择搜索目录' });
  await dialog.getByRole('button', { name: '项目资料', exact: true }).click();
  await dialog.getByRole('button', { name: '搜索此目录及子目录' }).click();
  await expect(matches).toHaveCount(2);
  await page.getByLabel('修改日期从').fill('2026-10-08');
  await page.getByLabel('修改日期到').fill('2026-10-08');
  await expect(matches).toHaveCount(1);
  await expect(matches.first()).toContainText('方案草稿');
  await page.getByLabel('修改日期到').fill('2026-10-07');
  await expect(page.getByText('日期范围无效')).toBeVisible();
  await page.getByRole('button', { name: '清除修改日期筛选' }).click();
  await expect(page.getByLabel('修改日期从')).toHaveValue('');
  await expect(matches).toHaveCount(2);
  await page.getByRole('button', { name: '清除目录筛选' }).click();
  await expect(page.getByRole('button', { name: '全部目录' })).toBeVisible();
  await page.getByLabel('修改日期从').fill('2026-10-08');
  await expect(matches).toHaveCount(1);
  await page.getByRole('button', { name: '清除筛选', exact: true }).click();
  await expect(type).toHaveValue('all');
  await expect(page.getByPlaceholder('搜索文件或文件夹')).toHaveValue('项目计划');
  await expect(matches).toHaveCount(2);
});

test('shows mobile trash expiry and opens the actual restore destination', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/');
  const trashButton = page.getByRole('button', { name: '回收站', exact: true });
  await expect(trashButton).toBeVisible();
  const folderId = await page.evaluate(async () => {
    const entry = performance.getEntriesByType('resource').find(resource => new URL(resource.name).pathname === '/src/services/api.ts');
    if (!entry) throw new Error('Demo API is unavailable');
    const { api } = await import(entry.name);
    const { root } = await api.root();
    const folder = await api.createFolder(root.id, '恢复测试目录');
    for (const fileName of ['恢复原目录.txt', '恢复到根目录.txt']) {
      const file = await api.upload(folder.id, new File(['sample'], fileName));
      await api.deleteFile(file.id);
    }
    return Number(folder.id);
  });
  await trashButton.click();
  const original = page.locator('.trash-row').filter({ hasText: '恢复原目录.txt' });
  await expect(original.locator('.trash-expiry')).toBeVisible();
  await expect(original.locator('.trash-expiry')).toContainText('后清理');
  await original.getByRole('button', { name: '恢复', exact: true }).click();
  await expect(page.getByText('已恢复到原文件夹「恢复测试目录」')).toBeVisible();
  await page.getByRole('button', { name: '打开所在文件夹' }).click();
  await expect(page.getByRole('heading', { name: '恢复测试目录', exact: true })).toBeVisible();
  await expect(page.locator('.file-list-row').filter({ hasText: '恢复原目录.txt' })).toBeVisible();
  await page.evaluate(async id => {
    const entry = performance.getEntriesByType('resource').find(resource => new URL(resource.name).pathname === '/src/services/api.ts');
    if (!entry) throw new Error('Demo API is unavailable');
    const { api } = await import(entry.name);
    await api.deleteFolder(id);
  }, folderId);
  await trashButton.click();
  await page.locator('.trash-row').filter({ hasText: '恢复到根目录.txt' }).getByRole('button', { name: '恢复', exact: true }).click();
  await expect(page.getByText('原文件夹不可用，已恢复到我的空间（根目录）')).toBeVisible();
  await page.getByRole('button', { name: '打开所在文件夹' }).click();
  await expect(page.getByRole('heading', { name: '我的空间', exact: true })).toBeVisible();
  await expect(page.locator('.file-list-row').filter({ hasText: '恢复到根目录.txt' })).toBeVisible();
});
